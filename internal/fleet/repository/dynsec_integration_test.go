//go:build integration

// Runs DynSec against a real Mosquitto 2.1 with the dynamic security plugin
// (deploy/mosquitto/mosquitto.conf):
//
//	TEST_MQTT_URL=tcp://localhost:1883 TEST_MQTT_PASSWORD=<admin password> \
//	  go test -tags integration ./internal/fleet/repository/
package repository

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/mqttx"
)

func brokerOrSkip(t *testing.T) (string, string) {
	t.Helper()
	url, pw := os.Getenv("TEST_MQTT_URL"), os.Getenv("TEST_MQTT_PASSWORD")
	if url == "" {
		t.Skip("TEST_MQTT_URL not set")
	}
	return url, pw
}

func pilotClient(url, user, pw string) (mqtt.Client, error) {
	c := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(url).SetClientID("pilot-" + uuid.NewString()[:8]).
		SetUsername(user).SetPassword(pw).SetAutoReconnect(false).SetConnectTimeout(3 * time.Second))
	tok := c.Connect()
	tok.WaitTimeout(5 * time.Second)
	return c, tok.Error()
}

type inbox struct {
	mu  sync.Mutex
	got map[string]int
}

func (b *inbox) add(topic string, _ []byte) {
	b.mu.Lock()
	b.got[topic]++
	b.mu.Unlock()
}

func (b *inbox) has(topic string) bool {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		n := b.got[topic]
		b.mu.Unlock()
		if n > 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func TestDynSecAgainstMosquitto(t *testing.T) {
	url, adminPW := brokerOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	backend, err := mqttx.Connect(ctx, mqttx.Options{URL: url, Username: "admin", Password: adminPW, ClientID: "c2-test"}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	d, err := NewDynSec(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	connects := backend.Connects()
	granted, err := d.EnsureSetup(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if granted {
		if err := backend.WaitReconnect(ctx, connects); err != nil {
			t.Fatal(err)
		}
	}
	if granted, err = d.EnsureSetup(ctx, "admin"); err != nil || granted {
		t.Fatalf("second setup: granted=%v err=%v", granted, err)
	}

	box := &inbox{got: map[string]int{}}
	if err := backend.Subscribe(ctx, "thing/product/#", 0, box.add); err != nil {
		t.Fatal(err)
	}
	if err := backend.Subscribe(ctx, "sys/product/#", 0, box.add); err != nil {
		t.Fatal(err)
	}

	rc := "TESTRC" + uuid.NewString()[:8]
	ac := "TESTAC" + uuid.NewString()[:8]
	if err := d.Upsert(ctx, rc, "first-password"); err != nil {
		t.Fatal(err)
	}
	if err := d.Upsert(ctx, rc, "second-password"); err != nil {
		t.Fatal(err)
	}
	if c, err := pilotClient(url, rc, "first-password"); err == nil {
		c.Disconnect(0)
		t.Fatal("old password must be refused after Upsert")
	}
	pilot, err := pilotClient(url, rc, "second-password")
	if err != nil {
		t.Fatalf("pilot login: %v", err)
	}
	pub := func(topic string) {
		pilot.Publish(topic, 0, false, []byte(`{}`)).WaitTimeout(2 * time.Second)
	}

	pub("sys/product/" + rc + "/status")
	if !box.has("sys/product/" + rc + "/status") {
		t.Fatal("own status topic must pass")
	}
	pub("thing/product/OTHERSN123/osd")
	pub("thing/product/" + ac + "/osd")
	if box.has("thing/product/OTHERSN123/osd") || box.has("thing/product/"+ac+"/osd") {
		t.Fatal("other SNs must be refused before SetAircraft")
	}

	if err := d.AllowAircraft(ctx, rc, ac); err != nil {
		t.Fatal(err)
	}
	// Changing the role disconnects the pilot (Mosquitto behaviour);
	// Pilot 2 reconnects by itself.
	time.Sleep(200 * time.Millisecond)
	if pilot.IsConnectionOpen() {
		t.Log("note: broker did not disconnect the pilot after a role change")
	}
	pilot.Disconnect(0)
	if pilot, err = pilotClient(url, rc, "second-password"); err != nil {
		t.Fatal(err)
	}
	pub("thing/product/" + ac + "/osd")
	if !box.has("thing/product/" + ac + "/osd") {
		t.Fatal("aircraft osd must pass after AllowAircraft")
	}
	// Allowing the same aircraft again must not disconnect the pilot.
	if err := d.AllowAircraft(ctx, rc, ac); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if !pilot.IsConnectionOpen() {
		t.Fatal("repeat AllowAircraft disconnected the pilot")
	}

	// Subscribing to its own services topic is allowed, someone else's not.
	tok := pilot.Subscribe("thing/product/"+rc+"/services", 0, nil)
	tok.WaitTimeout(2 * time.Second)
	if r := tok.(*mqtt.SubscribeToken).Result()["thing/product/"+rc+"/services"]; r == 0x80 {
		t.Fatal("own services subscribe refused")
	}
	tok = pilot.Subscribe("thing/product/OTHERSN123/services", 0, nil)
	tok.WaitTimeout(2 * time.Second)
	if r := tok.(*mqtt.SubscribeToken).Result()["thing/product/OTHERSN123/services"]; r != 0x80 {
		t.Fatalf("foreign subscribe result %#x, want 0x80", r)
	}

	if err := d.RevokeAircraft(ctx, rc, ac); err != nil {
		t.Fatal(err)
	}
	pilot.Disconnect(0)
	if pilot, err = pilotClient(url, rc, "second-password"); err != nil {
		t.Fatal(err)
	}
	box.mu.Lock()
	delete(box.got, "thing/product/"+ac+"/osd")
	box.mu.Unlock()
	pub("thing/product/" + ac + "/osd")
	if box.has("thing/product/" + ac + "/osd") {
		t.Fatal("aircraft osd must be refused after RevokeAircraft")
	}

	// The DRC login reaches the controller's drc topics and nothing else.
	user, _, err := d.GrantDRC(ctx, rc)
	if err != nil {
		t.Fatal(err)
	}
	user, pw, err := d.GrantDRC(ctx, rc) // again: a fresh password
	if err != nil {
		t.Fatal(err)
	}
	drc, err := pilotClient(url, user, pw)
	if err != nil {
		t.Fatalf("drc login: %v", err)
	}
	drc.Publish("thing/product/"+rc+"/drc/up", 0, false, []byte(`{}`)).WaitTimeout(2 * time.Second)
	drc.Publish("thing/product/"+rc+"/osd", 0, false, []byte(`{}`)).WaitTimeout(2 * time.Second)
	if !box.has("thing/product/"+rc+"/drc/up") || box.has("thing/product/"+rc+"/osd") {
		t.Fatalf("drc rights: %v", box.got)
	}
	for topic, refused := range map[string]bool{"thing/product/" + rc + "/drc/down": false, "thing/product/" + rc + "/services": true} {
		tok := drc.Subscribe(topic, 0, nil)
		tok.WaitTimeout(2 * time.Second)
		if r := tok.(*mqtt.SubscribeToken).Result()[topic]; (r == 0x80) != refused {
			t.Fatalf("drc subscribe %s: %#x", topic, r)
		}
	}
	if err := d.RevokeDRC(ctx, rc); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if drc.IsConnectionOpen() {
		t.Fatal("RevokeDRC must end the connection")
	}
	if err := d.RevokeDRC(ctx, rc); err != nil {
		t.Fatalf("revoke twice: %v", err)
	}

	if err := d.Disable(ctx, rc); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if pilot.IsConnectionOpen() {
		t.Fatal("disable must disconnect the pilot")
	}
	if c, err := pilotClient(url, rc, "second-password"); err == nil {
		c.Disconnect(0)
		t.Fatal("disabled user must not log in")
	}
	if err := d.Enable(ctx, rc); err != nil {
		t.Fatal(err)
	}
	c, err := pilotClient(url, rc, "second-password")
	if err != nil {
		t.Fatalf("enabled user login: %v", err)
	}
	c.Disconnect(0)

	if err := d.Delete(ctx, rc); err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(ctx, rc); err != nil {
		t.Fatalf("delete twice: %v", err)
	}
	if c, err := pilotClient(url, rc, "second-password"); err == nil {
		c.Disconnect(0)
		t.Fatal("deleted user must not log in")
	}
}

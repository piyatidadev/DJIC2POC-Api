package mqttbridge

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestParseTopic(t *testing.T) {
	cases := []struct {
		topic string
		sn    string
		kind  Kind
		ok    bool
	}{
		{"thing/product/1581F6Q8D23CT00A/osd", "1581F6Q8D23CT00A", KindOSD, true},
		{"thing/product/5YSZL260021E9E/state", "5YSZL260021E9E", KindState, true},
		{"thing/product/abc/osd", "", "", false},       // too short
		{"thing/product/AB-CD1234/osd", "", "", false}, // bad char
		{"sys/product/1581F6Q8D23CT00A/status", "", "", false},
		{"thing/product/1581F6Q8D23CT00A/osd/x", "", "", false},
		{"thing/product/5YSZL260021E9E/drc/up", "5YSZL260021E9E", KindDRCUp, true},
		{"thing/product/5YSZL260021E9E/drc/down", "", "", false},
	}
	for _, c := range cases {
		sn, k, ok := ParseTopic(c.topic)
		if ok != c.ok || sn != c.sn || k != c.kind {
			t.Errorf("%s: got %q %q %v", c.topic, sn, k, ok)
		}
	}
}

func TestDecode(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m, ok := Decode("thing/product/AIRCRAFT01/osd",
		[]byte(`{"tid":"t","bid":"b","timestamp":1800000000500,"gateway":"RCSN000001","data":{"latitude":13.7}}`), now)
	if !ok {
		t.Fatal("not decoded")
	}
	if m.SN != "AIRCRAFT01" || m.Gateway != "RCSN000001" || m.Kind != KindOSD || m.Received != now {
		t.Fatalf("bad message %+v", m)
	}
	if m.DeviceTS.UnixMilli() != 1800000000500 {
		t.Fatalf("device ts %v", m.DeviceTS)
	}
	// Gateway missing: the device is its own gateway.
	m, ok = Decode("thing/product/RCSN000001/osd", []byte(`{"data":{}}`), now)
	if !ok || m.Gateway != "RCSN000001" {
		t.Fatalf("gateway default: %+v %v", m, ok)
	}
	if _, ok := Decode("thing/product/RCSN000001/osd", []byte(`{"tid":"x"}`), now); ok {
		t.Fatal("message without data accepted")
	}
	if _, ok := Decode("thing/product/RCSN000001/osd", []byte(`not json`), now); ok {
		t.Fatal("bad json accepted")
	}
}

type fakePS struct {
	mu   sync.Mutex
	subs map[string]func(string, []byte)
}

func (f *fakePS) Subscribe(_ context.Context, topic string, _ byte, h func(string, []byte)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs[topic] = h
	return nil
}

func TestBridgeRoutesInOrder(t *testing.T) {
	ps := &fakePS{subs: map[string]func(string, []byte){}}
	b := New(ps, zerolog.Nop(), Options{Workers: 2, QueueSize: 16})
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	b.Handle(KindOSD, func(_ context.Context, m Message) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, m.TID)
		if len(got) == 3 {
			close(done)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	h := ps.subs["thing/product/+/osd"]
	if h == nil {
		t.Fatal("osd not subscribed")
	}
	if _, ok := ps.subs["thing/product/+/state"]; ok {
		t.Fatal("subscribed to a kind without sink")
	}
	for _, tid := range []string{"1", "2", "3"} {
		h("thing/product/AIRCRAFT01/osd", []byte(`{"tid":"`+tid+`","data":{}}`))
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout")
	}
	if got[0] != "1" || got[1] != "2" || got[2] != "3" {
		t.Fatalf("order %v", got)
	}
}

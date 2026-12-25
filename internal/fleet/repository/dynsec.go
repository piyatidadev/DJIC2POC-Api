package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
)

// Mosquitto dynamic security control topics.
const (
	DynsecTopic         = "$CONTROL/dynamic-security/v1"
	DynsecResponseTopic = "$CONTROL/dynamic-security/v1/response"
)

// Role names created by c2-server.
const (
	// RoleGateway is shared by every controller. %u is the MQTT username,
	// which is the controller SN, so each one only reaches its own topics.
	RoleGateway = "c2-gateway"
	// RoleBackend lets c2-server itself read and write every device topic.
	RoleBackend = "c2-backend"
	// rolePrefixRC + SN holds the aircraft topics of one controller.
	rolePrefixRC = "c2-rc-"
)

// PubSub is the part of the MQTT client dynsec needs (mqttx.Client).
type PubSub interface {
	Publish(ctx context.Context, topic string, qos byte, payload []byte) error
	Subscribe(ctx context.Context, topic string, qos byte, h func(topic string, payload []byte)) error
}

// DynSec implements usecase.MQTTUsers with Mosquitto's dynamic security
// plugin, over MQTT. c2-server's broker user must have the plugin's admin
// role.
type DynSec struct {
	ps      PubSub
	timeout time.Duration

	mu      sync.Mutex
	pending map[string]chan dynResponse
}

var _ usecase.MQTTUsers = (*DynSec)(nil)

type dynResponse struct {
	Command         string          `json:"command"`
	Error           string          `json:"error,omitempty"`
	Data            json.RawMessage `json:"data,omitempty"`
	CorrelationData string          `json:"correlationData,omitempty"`
}

// NewDynSec subscribes to the response topic.
func NewDynSec(ctx context.Context, ps PubSub) (*DynSec, error) {
	d := &DynSec{ps: ps, timeout: 10 * time.Second, pending: map[string]chan dynResponse{}}
	if err := ps.Subscribe(ctx, DynsecResponseTopic, 1, d.onResponse); err != nil {
		return nil, fmt.Errorf("subscribe dynsec responses: %w", err)
	}
	return d, nil
}

func (d *DynSec) onResponse(_ string, payload []byte) {
	var msg struct {
		Responses []dynResponse `json:"responses"`
	}
	if json.Unmarshal(payload, &msg) != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range msg.Responses {
		if ch, ok := d.pending[r.CorrelationData]; ok {
			ch <- r
			delete(d.pending, r.CorrelationData)
		}
	}
}

// cmd is one dynamic security command; tolerate lists error texts that mean
// "already in the wanted state" (e.g. "already exists", "not found").
type cmd struct {
	body     map[string]any
	tolerate []string
}

func command(name string, kv ...any) cmd {
	b := map[string]any{"command": name}
	for i := 0; i+1 < len(kv); i += 2 {
		b[kv[i].(string)] = kv[i+1]
	}
	return cmd{body: b}
}

func (c cmd) ok(errText ...string) cmd { c.tolerate = errText; return c }

// send publishes the commands in one message (the plugin runs them in order)
// and waits for every response.
func (d *DynSec) send(ctx context.Context, cmds ...cmd) error {
	_, err := d.exchange(ctx, cmds...)
	return err
}

func (d *DynSec) exchange(ctx context.Context, cmds ...cmd) ([]dynResponse, error) {
	ids := make([]string, len(cmds))
	chans := make([]chan dynResponse, len(cmds))
	bodies := make([]map[string]any, len(cmds))
	d.mu.Lock()
	for i, c := range cmds {
		ids[i] = uuid.NewString()
		chans[i] = make(chan dynResponse, 1)
		d.pending[ids[i]] = chans[i]
		c.body["correlationData"] = ids[i]
		bodies[i] = c.body
	}
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		for _, id := range ids {
			delete(d.pending, id)
		}
		d.mu.Unlock()
	}()

	payload, err := json.Marshal(map[string]any{"commands": bodies})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	if err := d.ps.Publish(ctx, DynsecTopic, 1, payload); err != nil {
		return nil, fmt.Errorf("dynsec publish: %w", err)
	}
	out := make([]dynResponse, len(cmds))
	var errs []error
	for i, c := range cmds {
		select {
		case r := <-chans[i]:
			out[i] = r
			if r.Error != "" && !tolerated(r.Error, c.tolerate) {
				errs = append(errs, fmt.Errorf("dynsec %s: %s", r.Command, r.Error))
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("dynsec %v: no response: %w", c.body["command"], ctx.Err())
		}
	}
	return out, errors.Join(errs...)
}

// clientRoles returns the client's role names, or ok=false if it does not
// exist.
func (d *DynSec) clientRoles(ctx context.Context, username string) (map[string]bool, bool, error) {
	rs, err := d.exchange(ctx, command("getClient", "username", username).ok(notFound))
	if err != nil {
		return nil, false, err
	}
	if rs[0].Error != "" {
		return nil, false, nil
	}
	var data struct {
		Client struct {
			Roles []struct {
				Rolename string `json:"rolename"`
			} `json:"roles"`
		} `json:"client"`
	}
	if err := json.Unmarshal(rs[0].Data, &data); err != nil {
		return nil, false, fmt.Errorf("dynsec getClient: %w", err)
	}
	out := map[string]bool{}
	for _, r := range data.Client.Roles {
		out[r.Rolename] = true
	}
	return out, true, nil
}

// roleTopics returns the topics of a role's ACLs, or ok=false if the role
// does not exist.
func (d *DynSec) roleTopics(ctx context.Context, role string) (map[string]bool, bool, error) {
	rs, err := d.exchange(ctx, command("getRole", "rolename", role).ok(notFound))
	if err != nil {
		return nil, false, err
	}
	if rs[0].Error != "" {
		return nil, false, nil
	}
	var data struct {
		Role struct {
			ACLs []acl `json:"acls"`
		} `json:"role"`
	}
	if err := json.Unmarshal(rs[0].Data, &data); err != nil {
		return nil, false, fmt.Errorf("dynsec getRole: %w", err)
	}
	out := map[string]bool{}
	for _, a := range data.Role.ACLs {
		out[a.Topic] = true
	}
	return out, true, nil
}

func tolerated(errText string, list []string) bool {
	e := strings.ToLower(errText)
	for _, t := range list {
		if strings.Contains(e, t) {
			return true
		}
	}
	return false
}

const (
	exists   = "already"
	notFound = "not found"
)

type acl struct {
	Type  string `json:"acltype"`
	Topic string `json:"topic"`
	Allow bool   `json:"allow"`
}

// gatewayACLs are the DJI Cloud API topics of a gateway (Pilot 2 remote
// controller), with %u standing for its SN.
func gatewayACLs() []acl {
	pub := []string{
		"thing/product/%u/osd", "thing/product/%u/state",
		"thing/product/%u/services_reply", "thing/product/%u/events",
		"thing/product/%u/requests", "thing/product/%u/property/set_reply",
		"thing/product/%u/drc/up", "sys/product/%u/status",
	}
	sub := []string{
		"thing/product/%u/services", "thing/product/%u/events_reply",
		"thing/product/%u/requests_reply", "thing/product/%u/property/set",
		"thing/product/%u/drc/down", "sys/product/%u/status_reply",
	}
	var out []acl
	for _, t := range pub {
		out = append(out, acl{"publishClientSend", t, true})
	}
	for _, t := range sub {
		out = append(out, acl{"subscribePattern", t, true}, acl{"publishClientReceive", t, true})
	}
	return out
}

func backendACLs() []acl {
	return []acl{
		{"publishClientSend", "thing/#", true}, {"publishClientSend", "sys/#", true},
		{"subscribePattern", "thing/#", true}, {"subscribePattern", "sys/#", true},
		{"publishClientReceive", "thing/#", true}, {"publishClientReceive", "sys/#", true},
	}
}

func (d *DynSec) ensureRole(ctx context.Context, name string, acls []acl) error {
	if err := d.send(ctx, command("createRole", "rolename", name, "acls", acls).ok(exists)); err != nil {
		return err
	}
	// The role may predate a change to the list: add any missing ACL.
	cmds := make([]cmd, 0, len(acls))
	for _, a := range acls {
		cmds = append(cmds, command("addRoleACL", "rolename", name, "acltype", a.Type,
			"topic", a.Topic, "allow", a.Allow, "priority", 0).ok(exists))
	}
	return d.send(ctx, cmds...)
}

// EnsureSetup creates the shared roles and gives c2-server's own user the
// backend role. Run it once at start. granted reports that the role was
// just added: Mosquitto then disconnects c2-server, which reconnects by
// itself, so the caller should wait for the connection before going on.
func (d *DynSec) EnsureSetup(ctx context.Context, backendUser string) (granted bool, err error) {
	if err := d.ensureRole(ctx, RoleGateway, gatewayACLs()); err != nil {
		return false, err
	}
	if err := d.ensureRole(ctx, RoleBackend, backendACLs()); err != nil {
		return false, err
	}
	roles, ok, err := d.clientRoles(ctx, backendUser)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("dynsec: broker user %q does not exist", backendUser)
	}
	if roles[RoleBackend] {
		return false, nil
	}
	return true, d.send(ctx, command("addClientRole", "username", backendUser, "rolename", RoleBackend))
}

// Upsert creates the controller's user with the gateway role and its own
// (still empty) aircraft role, or resets the password of an existing one.
// Roles are only added when missing, to avoid extra disconnects.
func (d *DynSec) Upsert(ctx context.Context, username, password string) error {
	acRole := rolePrefixRC + username
	if err := d.send(ctx, command("createRole", "rolename", acRole).ok(exists)); err != nil {
		return err
	}
	roles, ok, err := d.clientRoles(ctx, username)
	if err != nil {
		return err
	}
	if !ok {
		return d.send(ctx, command("createClient", "username", username, "password", password,
			"textname", "Pilot 2 "+username,
			"roles", []map[string]any{{"rolename": RoleGateway}, {"rolename": acRole}}))
	}
	cmds := []cmd{command("setClientPassword", "username", username, "password", password)}
	for _, r := range []string{RoleGateway, acRole} {
		if !roles[r] {
			cmds = append(cmds, command("addClientRole", "username", username, "rolename", r))
		}
	}
	cmds = append(cmds, command("enableClient", "username", username))
	return d.send(ctx, cmds...)
}

func (d *DynSec) Disable(ctx context.Context, username string) error {
	return d.send(ctx, command("disableClient", "username", username).ok(notFound))
}

func (d *DynSec) Enable(ctx context.Context, username string) error {
	return d.send(ctx, command("enableClient", "username", username).ok(notFound))
}

func (d *DynSec) Delete(ctx context.Context, username string) error {
	return d.send(ctx,
		command("deleteClient", "username", username).ok(notFound),
		command("deleteRole", "rolename", rolePrefixRC+username).ok(notFound),
	)
}

func aircraftACLs(aircraftSN string) []acl {
	return []acl{
		{"publishClientSend", "thing/product/" + aircraftSN + "/osd", true},
		{"publishClientSend", "thing/product/" + aircraftSN + "/state", true},
	}
}

// AllowAircraft adds the aircraft's topics to the controller's role unless
// they are there already (changing a role disconnects its clients).
func (d *DynSec) AllowAircraft(ctx context.Context, rcSN, aircraftSN string) error {
	role := rolePrefixRC + rcSN
	topics, ok, err := d.roleTopics(ctx, role)
	if err != nil {
		return err
	}
	var cmds []cmd
	if !ok { // user made before this role existed: create and attach it
		cmds = append(cmds, command("createRole", "rolename", role),
			command("addClientRole", "username", rcSN, "rolename", role))
		topics = map[string]bool{}
	}
	for _, a := range aircraftACLs(aircraftSN) {
		if !topics[a.Topic] {
			cmds = append(cmds, command("addRoleACL", "rolename", role, "acltype", a.Type,
				"topic", a.Topic, "allow", a.Allow, "priority", 0).ok(exists))
		}
	}
	if len(cmds) == 0 {
		return nil
	}
	return d.send(ctx, cmds...)
}

// RevokeAircraft removes the aircraft's topics from the controller's role.
func (d *DynSec) RevokeAircraft(ctx context.Context, rcSN, aircraftSN string) error {
	role := rolePrefixRC + rcSN
	topics, ok, err := d.roleTopics(ctx, role)
	if err != nil || !ok {
		return err
	}
	var cmds []cmd
	for _, a := range aircraftACLs(aircraftSN) {
		if topics[a.Topic] {
			cmds = append(cmds, command("removeRoleACL", "rolename", role, "acltype", a.Type,
				"topic", a.Topic).ok(notFound))
		}
	}
	if len(cmds) == 0 {
		return nil
	}
	return d.send(ctx, cmds...)
}

// drcName is the user and the role of a controller's second connection, the
// DRC link Pilot 2 opens while the console has flight control.
func drcName(rcSN string) string { return "drc-" + rcSN }

// GrantDRC makes a fresh login that reaches only the controller's drc topics.
// It replaces an older one, which drops a DRC link still using it.
func (d *DynSec) GrantDRC(ctx context.Context, rcSN string) (username, password string, err error) {
	name, down := drcName(rcSN), "thing/product/"+rcSN+"/drc/down"
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	password = hex.EncodeToString(b)
	return name, password, d.send(ctx,
		command("deleteClient", "username", name).ok(notFound),
		command("createRole", "rolename", name, "acls", []acl{
			{"publishClientSend", "thing/product/" + rcSN + "/drc/up", true},
			{"subscribePattern", down, true}, {"publishClientReceive", down, true},
		}).ok(exists),
		command("createClient", "username", name, "password", password, "textname", "Pilot 2 DRC "+rcSN,
			"roles", []map[string]any{{"rolename": name}}),
	)
}

func (d *DynSec) RevokeDRC(ctx context.Context, rcSN string) error {
	name := drcName(rcSN)
	return d.send(ctx,
		command("deleteClient", "username", name).ok(notFound),
		command("deleteRole", "rolename", name).ok(notFound),
	)
}

// NoBroker stands in for DynSec when MQTT_URL is not set (e.g. go run
// without Mosquitto): every change fails, so binding reports
// mqtt_unavailable instead of handing out a login that cannot work.
type NoBroker struct{}

var errNoBroker = errors.New("MQTT broker not configured (MQTT_URL)")

func (NoBroker) Upsert(context.Context, string, string) error         { return errNoBroker }
func (NoBroker) Disable(context.Context, string) error                { return errNoBroker }
func (NoBroker) Enable(context.Context, string) error                 { return errNoBroker }
func (NoBroker) Delete(context.Context, string) error                 { return errNoBroker }
func (NoBroker) AllowAircraft(context.Context, string, string) error  { return errNoBroker }
func (NoBroker) RevokeAircraft(context.Context, string, string) error { return errNoBroker }
func (NoBroker) RevokeDRC(context.Context, string) error              { return errNoBroker }
func (NoBroker) GrantDRC(context.Context, string) (string, string, error) {
	return "", "", errNoBroker
}

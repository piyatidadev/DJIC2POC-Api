package repository

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// fakeBroker answers dynamic security commands like Mosquitto: it keeps
// clients and roles and reports the same error texts.
type fakeBroker struct {
	mu      sync.Mutex
	h       func(string, []byte)
	clients map[string]map[string]bool // username → roles
	roles   map[string]map[string]bool // rolename → ACL topics
	kicks   map[string]int             // username → disconnects caused by changes
	log     []string
}

func newFakeBroker() *fakeBroker {
	return &fakeBroker{clients: map[string]map[string]bool{"admin": {}},
		roles: map[string]map[string]bool{}, kicks: map[string]int{}}
}

// kickRole counts a disconnect for every client in role, as Mosquitto does
// when a role's ACLs change.
func (b *fakeBroker) kickRole(role string) {
	for u, rs := range b.clients {
		if rs[role] {
			b.kicks[u]++
		}
	}
}

func (b *fakeBroker) Subscribe(_ context.Context, topic string, _ byte, h func(string, []byte)) error {
	if topic != DynsecResponseTopic {
		panic(topic)
	}
	b.h = h
	return nil
}

func (b *fakeBroker) Publish(_ context.Context, topic string, _ byte, p []byte) error {
	if topic != DynsecTopic {
		panic(topic)
	}
	var in struct {
		Commands []map[string]any `json:"commands"`
	}
	if err := json.Unmarshal(p, &in); err != nil {
		return err
	}
	var out []dynResponse
	b.mu.Lock()
	for _, c := range in.Commands {
		name := c["command"].(string)
		b.log = append(b.log, name)
		r := dynResponse{Command: name, CorrelationData: c["correlationData"].(string)}
		user, _ := c["username"].(string)
		role, _ := c["rolename"].(string)
		topic, _ := c["topic"].(string)
		switch name {
		case "createClient":
			if _, ok := b.clients[user]; ok {
				r.Error = "Client already exists"
			} else {
				b.clients[user] = map[string]bool{}
				for _, x := range c["roles"].([]any) {
					b.clients[user][x.(map[string]any)["rolename"].(string)] = true
				}
			}
		case "getClient":
			if rs, ok := b.clients[user]; !ok {
				r.Error = "Client not found"
			} else {
				var list []map[string]string
				for k := range rs {
					list = append(list, map[string]string{"rolename": k})
				}
				r.Data, _ = json.Marshal(map[string]any{"client": map[string]any{"username": user, "roles": list}})
			}
		case "getRole":
			if ts, ok := b.roles[role]; !ok {
				r.Error = "Role not found"
			} else {
				var list []acl
				for k := range ts {
					list = append(list, acl{"publishClientSend", k, true})
				}
				r.Data, _ = json.Marshal(map[string]any{"role": map[string]any{"rolename": role, "acls": list}})
			}
		case "deleteClient", "disableClient", "enableClient", "setClientPassword":
			if _, ok := b.clients[user]; !ok {
				r.Error = "Client not found"
			} else {
				b.kicks[user]++
				if name == "deleteClient" {
					delete(b.clients, user)
				}
			}
		case "createRole":
			if _, ok := b.roles[role]; ok {
				r.Error = "Role already exists"
			} else {
				b.roles[role] = map[string]bool{}
				acls, _ := c["acls"].([]any)
				for _, a := range acls {
					b.roles[role][a.(map[string]any)["topic"].(string)] = true
				}
			}
		case "deleteRole":
			if _, ok := b.roles[role]; !ok {
				r.Error = "Role not found"
			}
			b.kickRole(role)
			delete(b.roles, role)
			for _, rs := range b.clients {
				delete(rs, role)
			}
		case "addRoleACL":
			if b.roles[role][topic] {
				r.Error = "ACL with this topic already exists"
			} else {
				b.roles[role][topic] = true
				b.kickRole(role)
			}
		case "removeRoleACL":
			if !b.roles[role][topic] {
				r.Error = "ACL not found"
			} else {
				delete(b.roles[role], topic)
				b.kickRole(role)
			}
		case "addClientRole":
			if b.clients[user][role] {
				r.Error = "Internal error" // what Mosquitto 2.1.4 really answers
			} else if _, ok := b.roles[role]; !ok {
				r.Error = "Role not found"
			} else {
				b.clients[user][role] = true
				b.kicks[user]++
			}
		}
		out = append(out, r)
	}
	b.mu.Unlock()
	resp, _ := json.Marshal(map[string]any{"responses": out})
	go b.h(DynsecResponseTopic, resp)
	return nil
}

func TestDynSecLifecycle(t *testing.T) {
	ctx := context.Background()
	b := newFakeBroker()
	d, err := NewDynSec(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	granted, err := d.EnsureSetup(ctx, "admin")
	if err != nil || !granted {
		t.Fatalf("first setup granted=%v err=%v", granted, err)
	}
	granted, err = d.EnsureSetup(ctx, "admin")
	if err != nil || granted {
		t.Fatalf("second setup must change nothing: granted=%v err=%v", granted, err)
	}
	if b.kicks["admin"] != 1 {
		t.Fatalf("c2-server disconnected %d times, want 1", b.kicks["admin"])
	}
	if !b.clients["admin"][RoleBackend] || len(b.roles[RoleGateway]) == 0 {
		t.Fatalf("clients %v roles %v", b.clients, b.roles)
	}

	const rc, ac, ac2 = "5YSZL260021E9E", "1581F6Q8D243100A", "1581F6Q8D243100B"
	for range 2 { // second call takes the existing-client path
		if err := d.Upsert(ctx, rc, "pw"); err != nil {
			t.Fatal(err)
		}
	}
	if !b.clients[rc][RoleGateway] || !b.clients[rc][rolePrefixRC+rc] {
		t.Fatalf("rc roles %v", b.clients[rc])
	}

	if err := d.AllowAircraft(ctx, rc, ac); err != nil {
		t.Fatal(err)
	}
	kicks := b.kicks[rc]
	if err := d.AllowAircraft(ctx, rc, ac); err != nil {
		t.Fatal(err)
	}
	if b.kicks[rc] != kicks {
		t.Fatal("allowing a known aircraft again must not disconnect the controller")
	}
	if err := d.AllowAircraft(ctx, rc, ac2); err != nil {
		t.Fatal(err)
	}
	if len(b.roles[rolePrefixRC+rc]) != 4 {
		t.Fatalf("aircraft role %v", b.roles[rolePrefixRC+rc])
	}
	if err := d.RevokeAircraft(ctx, rc, ac); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokeAircraft(ctx, rc, ac); err != nil {
		t.Fatalf("revoke twice: %v", err)
	}
	if r := b.roles[rolePrefixRC+rc]; len(r) != 2 || !r["thing/product/"+ac2+"/osd"] {
		t.Fatalf("aircraft role %v", r)
	}

	for _, f := range []func(context.Context, string) error{d.Disable, d.Enable, d.Delete, d.Delete, d.Disable} {
		if err := f(ctx, rc); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := b.clients[rc]; ok {
		t.Fatal("client must be deleted")
	}
	if _, ok := b.roles[rolePrefixRC+rc]; ok {
		t.Fatal("aircraft role must be deleted")
	}
}

func TestAllowAircraftForUserWithoutRole(t *testing.T) {
	ctx := context.Background()
	b := newFakeBroker()
	d, _ := NewDynSec(ctx, b)
	b.clients["OLDRC1"] = map[string]bool{RoleGateway: true}
	if err := d.AllowAircraft(ctx, "OLDRC1", "AC0001"); err != nil {
		t.Fatal(err)
	}
	if !b.clients["OLDRC1"][rolePrefixRC+"OLDRC1"] || !b.roles[rolePrefixRC+"OLDRC1"]["thing/product/AC0001/state"] {
		t.Fatalf("clients %v roles %v", b.clients, b.roles)
	}
}

func TestDynSecReportsRealErrors(t *testing.T) {
	ctx := context.Background()
	b := newFakeBroker()
	d, _ := NewDynSec(ctx, b)
	// addClientRole to a role that does not exist is a real failure.
	err := d.send(ctx, command("addClientRole", "username", "admin", "rolename", "missing").ok(exists))
	if err == nil || !strings.Contains(err.Error(), "Role not found") {
		t.Fatalf("want Role not found, got %v", err)
	}
}

func TestGatewayACLsUseUsername(t *testing.T) {
	for _, a := range gatewayACLs() {
		if !strings.Contains(a.Topic, "/%u/") {
			t.Errorf("%s must be scoped to %%u", a.Topic)
		}
	}
}

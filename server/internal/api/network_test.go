// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
)

// fakeNet is a host with the net family: one applied model, a previous one while a change waits.
type fakeNet struct {
	mu       sync.Mutex
	current  json.RawMessage
	previous json.RawMessage // nil: nothing waits
	revertAt time.Time
	failNext string // the next apply fails its check with this message
}

const emptyNet = `{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[]}`

func (f *fakeNet) install(e *env) {
	f.current = json.RawMessage(emptyNet)
	e.agent.SetHandler("net.status", func(json.RawMessage) (any, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := map[string]any{"links": []any{}, "management": []string{"vmbr0"}, "agent_device": "vmbr1", "model": f.current,
			"pending": f.previous != nil, "dhcp_installed": true}
		if f.previous != nil {
			out["revert_at"] = f.revertAt
		}
		return out, nil
	})
	e.agent.SetHandler("net.apply", func(p json.RawMessage) (any, error) {
		var in struct {
			Model json.RawMessage `json:"model"`
			Check bool            `json:"check"`
		}
		_ = json.Unmarshal(p, &in)
		f.mu.Lock()
		defer f.mu.Unlock()
		same := norm(e.t, in.Model) == norm(e.t, f.current)
		changed := []string{}
		if !same {
			changed = append(changed, "/etc/ananas/net/state.json")
		}
		if in.Check {
			return map[string]any{"changed": changed, "pending": false, "leases": map[string]string{}}, nil
		}
		if f.previous != nil {
			return nil, agenttest.Fail("busy", "a network change waits for confirmation")
		}
		if f.failNext != "" {
			msg := f.failNext
			f.failNext = ""
			return nil, agenttest.Fail("exec_failed", "%s; the previous network configuration was put back", msg)
		}
		if same {
			return map[string]any{"changed": changed, "pending": false, "leases": map[string]string{}}, nil
		}
		f.previous, f.current = f.current, in.Model
		f.revertAt = time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		return map[string]any{"changed": changed, "pending": true, "revert_at": f.revertAt, "leases": map[string]string{}}, nil
	})
	e.agent.SetHandler("net.confirm", func(json.RawMessage) (any, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.previous = nil
		return map[string]any{"confirmed": true}, nil
	})
	e.agent.SetHandler("net.revert", func(json.RawMessage) (any, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.previous != nil {
			f.current, f.previous = f.previous, nil
		}
		return map[string]any{"reverted": true}, nil
	})
}

// expire is the revert timer of the host firing.
func (f *fakeNet) expire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current, f.previous = f.previous, nil
}

func netModel(networks ...map[string]any) map[string]any {
	if networks == nil {
		networks = []map[string]any{}
	}
	return map[string]any{"model": map[string]any{"name": "nas", "exclusive": false, "multichannel": false, "bonds": []any{}, "networks": networks}}
}

var lan2 = map[string]any{"id": "lan2", "device": "vmbr0", "vlan": 0, "address": "10.20.0.5/24", "dhcp": false, "mtu": 0}

type netStatus struct {
	Host struct {
		Pending bool `json:"pending"`
	} `json:"host"`
	Confirmed *struct {
		Name     string
		Networks []map[string]any
	} `json:"confirmed"`
	Candidate *struct {
		By string `json:"by"`
	} `json:"candidate"`
	Uses map[string][]string `json:"uses"`
}

func TestNetworkConfirmFlow(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	f := &fakeNet{}
	f.install(e)

	var st netStatus
	a.expect(200, a.do("GET", "/api/v1/network", nil)).into(t, &st)
	if st.Confirmed != nil || st.Candidate != nil || st.Host.Pending {
		t.Fatalf("fresh status: %+v", st)
	}
	v := e.viewer()
	if r := v.do("GET", "/api/v1/network", nil); r.status != 403 {
		t.Fatalf("a user read the networks: %d", r.status)
	}
	if r := v.do("POST", "/api/v1/network/apply", netModel(lan2)); r.status != 403 {
		t.Fatalf("a user changed the networks: %d", r.status)
	}
	for _, bad := range []map[string]any{
		{"model": map[string]any{"name": "nas", "exclusive": false, "multichannel": false, "bonds": []any{},
			"networks": []any{map[string]any{"id": "../x", "device": "vmbr0"}}}},
		{"model": netModel()["model"], "confirm_seconds": 5},
		{"model": netModel()["model"], "shell": "rm -rf /"},
	} {
		if r := a.do("POST", "/api/v1/network/apply", bad); r.status != 400 {
			t.Fatalf("%v: %d", bad, r.status)
		}
	}

	// Nothing waits: confirm refuses.
	if r := a.do("POST", "/api/v1/network/confirm", nil); r.status != 409 {
		t.Fatalf("confirm without a change: %d", r.status)
	}

	// Apply, then confirm.
	a.expect(200, a.do("POST", "/api/v1/network/apply", netModel(lan2)))
	if !strings.Contains(lastParams(t, e, "net.apply"), `"confirm_seconds":120`) {
		t.Fatalf("apply params: %s", lastParams(t, e, "net.apply"))
	}
	a.expect(200, a.do("GET", "/api/v1/network", nil)).into(t, &st)
	if st.Confirmed != nil || st.Candidate == nil || st.Candidate.By != "admin" || !st.Host.Pending {
		t.Fatalf("pending status: %+v", st)
	}
	if r := a.do("POST", "/api/v1/network/apply", netModel()); r.status != 409 {
		t.Fatalf("a second change while one waits: %d", r.status)
	}
	before := len(callsOf(e, "smb.config.apply"))
	a.expect(200, a.do("POST", "/api/v1/network/confirm", nil))
	a.expect(200, a.do("GET", "/api/v1/network", nil)).into(t, &st)
	if st.Confirmed == nil || len(st.Confirmed.Networks) != 1 || st.Candidate != nil || st.Host.Pending {
		t.Fatalf("confirmed status: %+v", st)
	}
	if len(callsOf(e, "smb.config.apply")) != before+1 {
		t.Fatal("the shares did not follow the confirmed change")
	}

	// A change nobody confirms: the host puts it back, the backend reports it once.
	lan3 := map[string]any{"id": "lan3", "device": "vmbr0", "address": "10.30.0.5/24"}
	a.expect(200, a.do("POST", "/api/v1/network/apply", netModel(lan2, lan3)))
	f.expire()
	a.expect(200, a.do("GET", "/api/v1/network", nil)).into(t, &st)
	a.expect(200, a.do("GET", "/api/v1/network", nil))
	if st.Candidate != nil || len(st.Confirmed.Networks) != 1 || e.countEvents("network.change.expired") != 1 {
		t.Fatalf("after expiry: %+v, %d events", st, e.countEvents("network.change.expired"))
	}

	// Revert by hand.
	a.expect(200, a.do("POST", "/api/v1/network/apply", netModel(lan2, lan3)))
	a.expect(200, a.do("POST", "/api/v1/network/revert", nil))
	a.expect(200, a.do("GET", "/api/v1/network", nil)).into(t, &st)
	if st.Candidate != nil || st.Host.Pending || len(st.Confirmed.Networks) != 1 || e.countEvents("network.change.reverted") != 1 {
		t.Fatalf("after revert: %+v", st)
	}

	// A check that fails: the agent put the previous model back at once.
	f.failNext = "10.30.0.1 does not answer from 10.30.0.5"
	if r := a.do("POST", "/api/v1/network/apply", netModel(lan2, lan3)); r.status < 400 {
		t.Fatalf("failed check: %d", r.status)
	}
	if e.countEvents("network.change.failed") != 1 {
		t.Fatal("no event for the failed check")
	}
	var rules int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM notify_rules WHERE pattern LIKE 'network.%'`).Scan(&rules)
	if rules != 4 { // 00011, and the failed certificate of 00012

		t.Fatalf("default network rules: %d", rules)
	}
}

func TestNetworkLimitsSharesAndExports(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	f := &fakeNet{}
	f.install(e)
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "alice", "password": goodPassword}))
	dhcp := map[string]any{"id": "cams", "device": "ens19", "dhcp": true}

	share := map[string]any{"dataset": "tank/nas/docs", "rw": []any{user("alice")}, "networks": []string{"lan2"}}
	if r := a.do("PUT", "/api/v1/shares/Docs", share); r.status != 400 {
		t.Fatalf("a share limited to an unknown network: %d", r.status)
	}
	a.expect(200, a.do("POST", "/api/v1/network/apply", netModel(lan2, dhcp)))
	if r := a.do("PUT", "/api/v1/shares/Docs", share); r.status != 400 {
		t.Fatalf("a share limited to a network not confirmed yet: %d", r.status)
	}
	a.expect(200, a.do("POST", "/api/v1/network/confirm", nil))
	if r := a.do("PUT", "/api/v1/shares/Docs", map[string]any{"dataset": "tank/nas/docs", "networks": []string{"cams"}}); r.status != 400 {
		t.Fatalf("a share limited to a DHCP network: %d", r.status)
	}
	a.expect(201, a.do("PUT", "/api/v1/shares/Docs", share))
	var model struct {
		Shares []map[string]any `json:"shares"`
	}
	_ = json.Unmarshal([]byte(lastParams(t, e, "smb.config.apply")), &model)
	if len(model.Shares) != 1 || norm(t, model.Shares[0]["hosts_allow"]) != `["10.20.0.0/24"]` {
		t.Fatalf("hosts allow sent to the agent: %+v", model)
	}

	// NFS: a client by network becomes its subnet; a client is an address or a network, not both.
	for _, bad := range []map[string]any{
		{"dataset": "tank/nas/docs", "clients": []any{map[string]any{"client": "10.0.0.9", "network": "lan2", "access": "rw"}}},
		{"dataset": "tank/nas/docs", "clients": []any{map[string]any{"access": "rw"}}},
		{"dataset": "tank/nas/docs", "clients": []any{map[string]any{"network": "cams", "access": "rw"}}},
	} {
		if r := a.do("PUT", "/api/v1/nfs/exports", bad); r.status != 400 {
			t.Fatalf("%v: %d", bad, r.status)
		}
	}
	a.expect(200, a.do("PUT", "/api/v1/nfs/exports", map[string]any{"dataset": "tank/nas/docs",
		"clients": []any{map[string]any{"network": "lan2", "access": "ro"}, map[string]any{"client": "192.168.10.50", "access": "rw"}}}))
	if got := lastParams(t, e, "nfs.exports.apply"); !strings.Contains(got, `{"access":"ro","client":"10.20.0.0/24"}`) || strings.Contains(got, `"network"`) {
		t.Fatalf("export sent to the agent: %s", got)
	}

	// A model that drops lan2 (or gives it DHCP) would widen the access: refused.
	var st netStatus
	a.expect(200, a.do("GET", "/api/v1/network", nil)).into(t, &st)
	if strings.Join(st.Uses["lan2"], ",") != "share Docs,export tank/nas/docs" {
		t.Fatalf("uses: %+v", st.Uses)
	}
	for _, m := range []map[string]any{netModel(dhcp), netModel(map[string]any{"id": "lan2", "device": "ens19", "dhcp": true})} {
		if r := a.do("POST", "/api/v1/network/apply", m); r.status != 409 || !strings.Contains(string(r.body), "lan2") {
			t.Fatalf("dropping a used network: %d %s", r.status, r.body)
		}
	}

	// A confirmed change of the subnet reaches the share.
	moved := map[string]any{"id": "lan2", "device": "vmbr0", "address": "10.21.0.5/24"}
	a.expect(200, a.do("POST", "/api/v1/network/apply", netModel(moved, dhcp)))
	a.expect(200, a.do("POST", "/api/v1/network/confirm", nil))
	_ = json.Unmarshal([]byte(lastParams(t, e, "smb.config.apply")), &model)
	if norm(t, model.Shares[0]["hosts_allow"]) != `["10.21.0.0/24"]` {
		t.Fatalf("hosts allow after the move: %+v", model.Shares[0])
	}

	// Drift checks the confirmed model with check: true; Re-apply sends it as it is, and a change already
	// waiting does not fail Re-apply.
	a.expect(200, a.do("POST", "/api/v1/system/drift/check", nil))
	if got := lastParams(t, e, "net.apply"); !strings.Contains(got, `"check":true`) || !strings.Contains(got, "10.21.0.5/24") {
		t.Fatalf("drift params: %s", got)
	}
	n := len(callsOf(e, "net.apply"))
	a.expect(204, a.do("POST", "/api/v1/system/reapply", nil))
	if c := callsOf(e, "net.apply"); len(c) != n+2 || strings.Contains(norm(t, c[n].Params), `"check"`) {
		t.Fatalf("re-apply sent %d net.apply calls", len(c)-n)
	}
	a.expect(200, a.do("POST", "/api/v1/network/apply", netModel(moved, dhcp, lan3())))
	a.expect(204, a.do("POST", "/api/v1/system/reapply", nil))
	a.expect(200, a.do("POST", "/api/v1/network/revert", nil))
}

func lan3() map[string]any {
	return map[string]any{"id": "lan3", "device": "vmbr0", "address": "10.30.0.5/24"}
}

// Invariant 11 (invariants): a confirmed network change on a database that has not adopted the host
// keeps the network but never rewrites the host's shares.
func TestNetworkConfirmNeverRewritesSharesBeforeAdoption(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	f := &fakeNet{}
	f.install(e)
	ananasShareOnHost(e)
	a.expect(200, a.do("POST", "/api/v1/network/apply", netModel(lan2)))
	var res struct {
		Confirmed   bool   `json:"confirmed"`
		SharesError string `json:"shares_error"`
	}
	a.expect(200, a.do("POST", "/api/v1/network/confirm", nil)).into(t, &res)
	if !res.Confirmed || !strings.Contains(res.SharesError, "not adopted") {
		t.Fatalf("confirm: %+v", res)
	}
	for _, op := range []string{"smb.config.apply", "nfs.exports.apply"} {
		if n := len(callsOf(e, op)); n != 0 {
			t.Fatalf("%s reached the agent %d times before the adoption", op, n)
		}
	}
}

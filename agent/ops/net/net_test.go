// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

const links = `[{"ifname":"lo","link_type":"loopback","mtu":65536,"operstate":"UNKNOWN","address":"00:00:00:00:00:00"},
{"ifname":"enp1s0","link_type":"ether","mtu":1500,"master":"vmbr0","operstate":"UP","address":"aa:00:00:00:00:01"},
{"ifname":"ens19","link_type":"ether","mtu":1500,"operstate":"DOWN","address":"aa:00:00:00:00:02"},
{"ifname":"ens20","link_type":"ether","mtu":1500,"operstate":"DOWN","address":"aa:00:00:00:00:03"},
{"ifname":"ens21","link_type":"ether","mtu":1500,"operstate":"UP","address":"aa:00:00:00:00:04"},
{"ifname":"ens22","link_type":"ether","mtu":1500,"operstate":"UP","address":"aa:00:00:00:00:05"},
{"ifname":"vmbr0","link_type":"ether","mtu":1500,"operstate":"UP","address":"aa:00:00:00:00:01","linkinfo":{"info_kind":"bridge","info_data":{"vlan_filtering":0}}},
{"ifname":"vmbr1","link_type":"ether","mtu":1500,"operstate":"UP","address":"aa:00:00:00:00:06","linkinfo":{"info_kind":"bridge","info_data":{"vlan_filtering":0}}},
{"ifname":"vmbr2","link_type":"ether","mtu":1500,"operstate":"UP","address":"aa:00:00:00:00:07","linkinfo":{"info_kind":"bridge","info_data":{"vlan_filtering":1}}},
{"ifname":"tap100i0","link_type":"ether","mtu":1500,"master":"vmbr0","operstate":"UNKNOWN","address":"aa:00:00:00:00:08","linkinfo":{"info_kind":"tun"}}]`

const addrs = `[{"ifname":"vmbr0","addr_info":[{"local":"192.168.10.200","prefixlen":24,"scope":"global"}]},
{"ifname":"vmbr1","addr_info":[{"local":"10.255.255.1","prefixlen":30,"scope":"global"}]},
{"ifname":"ens22","addr_info":[{"local":"10.9.9.1","prefixlen":24,"scope":"global"}]}]`

// runner answers the ip -j reads from its maps and succeeds every other command, recording all of them.
type runner struct {
	mu   sync.Mutex
	out  map[string]string
	fail map[string]bool
	// exists are commands that answer as "ip link add" does for an interface already there.
	exists map[string]bool
	calls  []string
}

func (r *runner) Run(_ context.Context, name string, args ...string) (sysexec.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	line := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, line)
	for k := range r.exists {
		if strings.HasPrefix(line, k) {
			return sysexec.Result{}, &sysexec.ExitError{Name: name, ExitCode: 2, Stderr: "RTNETLINK answers: File exists"}
		}
	}
	for k := range r.fail {
		if strings.HasPrefix(line, k) {
			return sysexec.Result{}, &sysexec.ExitError{Name: name, ExitCode: 1, Stderr: "failed"}
		}
	}
	return sysexec.Result{Stdout: []byte(r.out[line])}, nil
}

func (r *runner) ran(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

type bench struct {
	h     *optest.Harness
	r     *runner
	w     *sysexec.MemWriter
	files fstest.MapFS
	used  map[string]bool // addresses another device answers for
	d     Deps
}

func newBench(t *testing.T) *bench {
	files := fstest.MapFS{
		"etc/network/interfaces": {Data: []byte("auto vmbr0\niface vmbr0 inet static\n\taddress 192.168.10.200/24\n\tbridge-ports enp1s0\n" +
			"iface ens19 inet manual\niface ens21 inet static\n\taddress 10.8.8.1/24\n")},
		"usr/sbin/dhclient": {Data: []byte{}},
	}
	for _, p := range []string{"enp1s0", "ens19", "ens20", "ens21", "ens22"} {
		files["sys/class/net/"+p+"/device"] = &fstest.MapFile{Data: []byte{}}
	}
	r := &runner{out: map[string]string{
		"ip -j -d link show":              links,
		"ip -j -4 addr show":              addrs,
		"ip -j -4 route show default":     `[{"dst":"default","gateway":"192.168.10.1","dev":"vmbr0"}]`,
		"ip -j -4 addr show dev ens19":    `[{"ifname":"ens19","addr_info":[{"local":"10.1.1.50","prefixlen":24,"scope":"global"}]}]`,
		"ip -j -4 addr show dev ens19.30": `[]`,
	}, fail: map[string]bool{}, exists: map[string]bool{}}
	b := &bench{r: r, files: files, used: map[string]bool{}}
	b.w = &sysexec.MemWriter{}
	b.d = Deps{Sys: sysexec.System{Exec: r, Files: liveFS{files, b.w}, Write: b.w}, AgentDevice: "vmbr1", LockPath: t.TempDir() + "/lock",
		Probe: func(_ context.Context, _ string, a netip.Addr) (bool, error) { return b.used[a.String()], nil },
		Now:   func() time.Time { return time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC) },
		Sleep: func(context.Context, time.Duration) error { return nil }}
	b.h = optest.New(t, Ops(b.d))
	return b
}

// liveFS reads what the agent wrote, as the host would, over the fixed files of the bench.
type liveFS struct {
	base fstest.MapFS
	w    *sysexec.MemWriter
}

func (l liveFS) Open(name string) (fs.File, error) {
	data, ok, removed := l.w.Read("/" + name)
	if ok {
		return fstest.MapFS{name: {Data: []byte(data)}}.Open(name)
	}
	if removed {
		return nil, fs.ErrNotExist
	}
	return l.base.Open(name)
}

func reqOf(p string) registry.Request {
	return registry.Request{ID: "t", User: "tester", Client: "ananas-api", Params: json.RawMessage(p)}
}

func apply(model string) string { return `{"model":` + model + `,"confirm_seconds":60}` }

const secondary = `{"name":"nas","exclusive":true,"multichannel":false,"bonds":[],
	"networks":[{"id":"lan","device":"vmbr0","address":"192.168.10.230/24"}]}`

func TestSecondaryAddressIsConfirmOrRevert(t *testing.T) {
	b := newBench(t)
	var res applyResult
	b.h.Call("net.apply", apply(secondary), &res)
	if !res.Pending || res.RevertAt == nil || !res.RevertAt.Equal(time.Date(2026, 11, 19, 10, 1, 0, 0, time.UTC)) {
		t.Fatalf("result: %+v", res)
	}
	for _, want := range []string{
		"systemd-run --unit=ananas-net-revert --on-active=60 --timer-property=AccuracySec=1s /opt/ananas/bin/ananas-agent net-revert",
		"ip addr replace 192.168.10.230/24 dev vmbr0 noprefixroute",
		"ip rule add from 192.168.10.230 lookup 4200 priority 4200",
		"ip route replace 192.168.10.0/24 dev vmbr0 src 192.168.10.230 table 4200",
		"systemctl try-restart smbd.service",
	} {
		if !b.r.ran(want) {
			t.Errorf("not run: %s\nran: %s", want, strings.Join(b.r.calls, "\n"))
		}
	}
	// The bridge, its port, the management address and the main table are never touched.
	for _, c := range b.r.calls {
		if strings.Contains(c, "192.168.10.200") || strings.Contains(c, "enp1s0") || strings.Contains(c, "link set dev vmbr0") ||
			strings.Contains(c, "route replace default") || strings.Contains(c, "sysctl") && strings.Contains(c, "vmbr0") {
			t.Errorf("touched the management side: %s", c)
		}
	}
	bind := b.w.Files[BindConf]
	if !strings.Contains(bind, "interfaces = 127.0.0.1 192.168.10.230\n") || !strings.Contains(bind, "netbios name = NAS\n") ||
		!strings.Contains(b.w.Files[NFSConf], "host = 192.168.10.230\n") || !strings.Contains(b.w.Files[MDNSConf], `"address": "192.168.10.230"`) ||
		strings.Contains(b.w.Files[AvahiHosts], "nas.local") || !b.r.ran("systemctl restart ananas-mdns.service") {
		t.Fatalf("service files: %q %q %q %q", bind, b.w.Files[NFSConf], b.w.Files[MDNSConf], b.w.Files[AvahiHosts])
	}
	var st State
	_ = json.Unmarshal([]byte(b.w.Files[StateFile]), &st)
	if st.Previous == nil || len(st.Current.Networks) != 1 {
		t.Fatalf("state: %+v", st)
	}
	// A second change waits for the first one to be confirmed or reverted.
	b.h.Fail("net.apply", apply(secondary), apierr.Busy)
	var conf map[string]bool
	b.h.Call("net.confirm", `{}`, &conf)
	if !conf["confirmed"] || !b.r.ran("systemctl stop ananas-net-revert.timer") {
		t.Fatal("confirm did not stop the timer")
	}
	st = State{}
	_ = json.Unmarshal([]byte(b.w.Files[StateFile]), &st)
	if st.Previous != nil || st.RevertAt != nil {
		t.Fatalf("confirmed state: %+v", st)
	}
	b.h.Call("net.confirm", `{}`, &conf)
	if conf["confirmed"] {
		t.Fatal("nothing waited")
	}
	// The same model again changes nothing and arms nothing.
	b.r.calls = nil
	b.h.Call("net.apply", apply(secondary), &res)
	if res.Pending || len(res.Changed) != 0 || b.r.ran("systemd-run") {
		t.Fatalf("unchanged model: %+v", res)
	}
}

func TestRevertPutsThePreviousModelBack(t *testing.T) {
	b := newBench(t)
	b.h.Call("net.apply", apply(secondary), nil)
	b.r.calls = nil
	if err := Revert(context.Background(), b.d); err != nil {
		t.Fatal(err)
	}
	if !b.r.ran("ip addr del 192.168.10.230/24 dev vmbr0") || !b.r.ran("ip rule del priority 4200") || !b.r.ran("ip route flush table 4200") {
		t.Fatalf("revert ran: %s", strings.Join(b.r.calls, "\n"))
	}
	var st State
	_ = json.Unmarshal([]byte(b.w.Files[StateFile]), &st)
	if st.Previous != nil || len(st.Current.Networks) != 0 || !strings.HasPrefix(b.w.Files[BindConf], Header) ||
		strings.Contains(b.w.Files[BindConf], "interfaces") || !b.w.Removed[NFSConf] {
		t.Fatalf("after revert: %+v %q", st, b.w.Files[BindConf])
	}
	var rev map[string]bool
	b.h.Call("net.revert", `{}`, &rev)
	if rev["reverted"] {
		t.Fatal("nothing left to revert")
	}
}

func TestBootDropsAnUnconfirmedChange(t *testing.T) {
	b := newBench(t)
	b.h.Call("net.apply", apply(secondary), nil)
	b.r.calls = nil
	if err := Boot(context.Background(), b.d); err != nil {
		t.Fatal(err)
	}
	var st State
	_ = json.Unmarshal([]byte(b.w.Files[StateFile]), &st)
	if st.Previous != nil || len(st.Current.Networks) != 0 || b.r.ran("ip addr replace") {
		t.Fatalf("boot kept the unconfirmed change: %+v %v", st, b.r.calls)
	}
}

func TestBootAppliesTheConfirmedModel(t *testing.T) {
	b := newBench(t)
	b.h.Call("net.apply", apply(secondary), nil)
	b.h.Call("net.confirm", `{}`, nil)
	b.r.calls = nil
	if err := Boot(context.Background(), b.d); err != nil || !b.r.ran("ip addr replace 192.168.10.230/24 dev vmbr0 noprefixroute") {
		t.Fatalf("boot: %v %v", err, b.r.calls)
	}
}

func TestAnAddressInUseIsRefused(t *testing.T) {
	b := newBench(t)
	b.used["192.168.10.230"] = true
	b.h.Fail("net.apply", apply(secondary), apierr.AlreadyExists)
	if b.r.ran("systemd-run") || len(b.w.Files) != 0 {
		t.Fatal("something changed")
	}
	// An address of this host, the management one or the agent channel's, is refused before any probe.
	for _, a := range []string{"192.168.10.200/24", "10.9.9.1/24", "10.255.255.2/30"} {
		b.h.Fail("net.apply", apply(`{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":"x","device":"vmbr0","address":"`+a+`"}]}`), apierr.InvalidParams)
	}
}

func TestAFailedCheckRevertsAtOnce(t *testing.T) {
	b := newBench(t)
	b.r.fail["ping"] = true
	jumbo := `{"name":"","exclusive":false,"multichannel":false,"bonds":[],
		"networks":[{"id":"san","device":"ens19","address":"10.1.1.5/24","mtu":9000,"check_target":"10.1.1.9"}]}`
	_, aerr := b.h.Reg.Invoke(context.Background(), "net.apply", reqOf(apply(jumbo)))
	if aerr == nil || aerr.Code != apierr.ExecFailed || !strings.Contains(aerr.Message, "does not carry the MTU") ||
		!strings.Contains(aerr.Message, "put back") {
		t.Fatalf("error: %v", aerr)
	}
	for _, want := range []string{"ip link set dev ens19 mtu 9000", "ping -n -q -c 3 -W 2 -I 10.1.1.5 -M do -s 8972 10.1.1.9",
		"ip addr del 10.1.1.5/24 dev ens19", "ip link set dev ens19 mtu 1500", "ip link set dev ens19 down"} {
		if !b.r.ran(want) {
			t.Errorf("not run: %s", want)
		}
	}
	var st State
	_ = json.Unmarshal([]byte(b.w.Files[StateFile]), &st)
	if st.Previous != nil || len(st.Current.Networks) != 0 {
		t.Fatalf("state after a failed check: %+v", st)
	}
}

func TestBondVLANAndDHCP(t *testing.T) {
	b := newBench(t)
	model := `{"name":"nas","exclusive":true,"multichannel":true,
		"bonds":[{"name":"anabond0","mode":"active-backup","ports":["ens19","ens20"]}],
		"networks":[{"id":"san","device":"anabond0","address":"10.1.1.5/24","gateway":"10.1.1.1"},
		{"id":"cam","device":"anabond0","vlan":30,"dhcp":true},
		{"id":"iot","device":"vmbr0","vlan":40,"address":"10.40.0.5/24"}]}`
	b.r.out["ip -j -4 addr show dev anabond0.30"] = `[{"addr_info":[{"local":"10.30.0.7","prefixlen":24,"scope":"global"}]}]`
	var res applyResult
	b.h.Call("net.apply", apply(model), &res)
	if res.Leases["anabond0.30"] != "10.30.0.7/24" {
		t.Fatalf("leases: %+v", res.Leases)
	}
	for _, want := range []string{
		"ip link add anabond0 type bond mode active-backup miimon 100",
		"ip link set dev ens19 master anabond0", "ip link set dev ens20 master anabond0",
		"sysctl -q -w net/ipv4/conf/anabond0/arp_ignore=1",
		"ip route replace default via 10.1.1.1 dev anabond0 table 4200",
		"ip link add link anabond0 name anabond0.30 type vlan id 30",
		"systemd-run --unit=ananas-dhcp-anabond0.30 --property=Restart=on-failure --property=RestartSec=10 /usr/sbin/dhclient -d -4 -sf /opt/ananas/bin/ananas-dhcp-hook",
		"ip link add link vmbr0 name vmbr0.40 type vlan id 40",
		"ip addr replace 10.40.0.5/24 dev vmbr0.40 noprefixroute",
		"ip rule add from 10.40.0.5 lookup 4202 priority 4202",
	} {
		if !b.r.ran(want) {
			t.Errorf("not run: %s", want)
		}
	}
	bind := b.w.Files[BindConf]
	if !strings.Contains(bind, "interfaces = 127.0.0.1 anabond0.30 10.1.1.5 10.40.0.5\n") || !strings.Contains(bind, "server multi channel support = yes") ||
		b.w.Files[NFSConf] != "" {
		t.Fatalf("bind: %q nfs: %q", bind, b.w.Files[NFSConf])
	}
}

func TestValidationRefusesWhatBelongsToProxmox(t *testing.T) {
	b := newBench(t)
	net := func(n string) string {
		return apply(`{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[` + n + `]}`)
	}
	for _, c := range []string{
		`{"id":"a","device":"enp1s0","address":"10.1.1.5/24"}`,                                     // the management bridge's port
		`{"id":"a","device":"ens21","address":"10.1.1.5/24"}`,                                      // configured by Proxmox
		`{"id":"a","device":"ens22","address":"10.1.1.5/24"}`,                                      // has an address
		`{"id":"a","device":"vmbr1","address":"10.1.1.5/24"}`,                                      // the agent channel
		`{"id":"a","device":"vmbr0","address":"10.1.1.5/24","mtu":9000,"check_target":"10.1.1.9"}`, // MTU of a Proxmox bridge
		`{"id":"a","device":"vmbr0","dhcp":true}`,                                                  // DHCP on the management bridge
		`{"id":"a","device":"vmbr2","vlan":5,"address":"10.1.1.5/24"}`,                             // VLAN-aware bridge
		`{"id":"a","device":"tap100i0","address":"10.1.1.5/24"}`,                                   // a guest
		`{"id":"a","device":"ens19","address":"10.1.1.5/24","mtu":9000}`,                           // jumbo without a check target
		`{"id":"a","device":"ens19","address":"10.1.1.0/24"}`,                                      // network address
		`{"id":"a","device":"ens19","address":"10.1.1.255/24"}`,                                    // broadcast
		`{"id":"a","device":"ens19","address":"127.0.0.5/8"}`,
		`{"id":"a","device":"ens19","address":"169.254.1.1/16"}`,
		`{"id":"a","device":"ens19","address":"10.1.1.5/31"}`,
		`{"id":"a","device":"ens19","address":"fd00::5/64"}`,
		`{"id":"a","device":"ens19","address":"10.1.1.5/24","gateway":"10.2.2.1"}`,
		`{"id":"a","device":"ens19","address":"10.1.1.5/24","check_target":"10.7.7.7"}`,
		`{"id":"a","device":"ens19","dhcp":true,"address":"10.1.1.5/24"}`,
		`{"id":"a","device":"ens19","vlan":4095,"address":"10.1.1.5/24"}`,
		`{"id":"a","device":"ens19","address":"10.1.1.5/24"},{"id":"b","device":"ens20","address":"10.1.1.6/24"}`, // one subnet twice
		`{"id":"a","device":"ens19","address":"10.1.1.5/24"},{"id":"a","device":"ens20","address":"10.2.1.6/24"}`, // one id twice
	} {
		if _, aerr := b.h.Reg.Invoke(context.Background(), "net.apply", reqOf(net(c))); aerr == nil || aerr.Code != apierr.InvalidParams {
			t.Errorf("%s: %v", c, aerr)
		}
	}
	for _, c := range []string{
		`{"name":"","exclusive":false,"multichannel":false,"bonds":[{"name":"bond0","mode":"active-backup","ports":["ens19","ens20"]}],"networks":[{"id":"a","device":"bond0","address":"10.1.1.5/24"}]}`,
		`{"name":"","exclusive":false,"multichannel":false,"bonds":[{"name":"anabond0","mode":"balance-rr","ports":["ens19","ens20"]}],"networks":[{"id":"a","device":"anabond0","address":"10.1.1.5/24"}]}`,
		`{"name":"","exclusive":false,"multichannel":false,"bonds":[{"name":"anabond0","mode":"active-backup","ports":["ens19","enp1s0"]}],"networks":[{"id":"a","device":"anabond0","address":"10.1.1.5/24"}]}`,
		`{"name":"","exclusive":false,"multichannel":false,"bonds":[{"name":"anabond0","mode":"active-backup","ports":["ens19","ens20"]}],"networks":[]}`,
		`{"name":"","exclusive":false,"multichannel":false,"bonds":[{"name":"anabond0","mode":"active-backup","ports":["ens19","ens20"]}],"networks":[{"id":"a","device":"ens19","address":"10.1.1.5/24"}]}`,
		`{"name":"NAS","exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":"a","device":"ens19","address":"10.1.1.5/24"}]}`,
		`{"name":"nas","exclusive":true,"multichannel":false,"bonds":[],"networks":[]}`,
	} {
		if _, aerr := b.h.Reg.Invoke(context.Background(), "net.apply", reqOf(apply(c))); aerr == nil || aerr.Code != apierr.InvalidParams {
			t.Errorf("%s: %v", c, aerr)
		}
	}
	if len(b.w.Files) != 0 || b.r.ran("systemd-run") || b.r.ran("ip addr") {
		t.Fatal("a refused model changed something")
	}
}

func TestMaliciousInputIsRefusedBeforeAnyCommand(t *testing.T) {
	b := newBench(t)
	evil := []string{"ens19; reboot", "$(id)", "ens19\n", "-dev", "../ens19", "ens19 up", "`id`", "ens19'", "a\\b", "verylonginterfacename0"}
	for _, e := range evil {
		js, _ := json.Marshal(e)
		for _, m := range []string{
			`{"name":` + string(js) + `,"exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":"a","device":"ens19","address":"10.1.1.5/24"}]}`,
			`{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":` + string(js) + `,"device":"ens19","address":"10.1.1.5/24"}]}`,
			`{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":"a","device":` + string(js) + `,"address":"10.1.1.5/24"}]}`,
			`{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":"a","device":"ens19","address":` + string(js) + `}]}`,
			`{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":"a","device":"ens19","address":"10.1.1.5/24","gateway":` + string(js) + `}]}`,
			`{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[{"id":"a","device":"ens19","address":"10.1.1.5/24","check_target":` + string(js) + `}]}`,
			`{"name":"","exclusive":false,"multichannel":false,"bonds":[{"name":"anabond0","mode":"active-backup","ports":["ens20",` + string(js) + `]}],"networks":[{"id":"a","device":"anabond0","address":"10.1.1.5/24"}]}`,
		} {
			if _, aerr := b.h.Reg.Invoke(context.Background(), "net.apply", reqOf(apply(m))); aerr == nil || aerr.Code != apierr.InvalidParams {
				t.Errorf("%q accepted: %v", e, aerr)
			}
		}
	}
	b.h.Fail("net.apply", `{"model":`+secondary+`,"confirm_seconds":5}`, apierr.InvalidParams)
	b.h.Fail("net.apply", `{"model":`+secondary+`,"extra":1}`, apierr.InvalidParams)
	for _, c := range b.r.calls {
		if !strings.HasPrefix(c, "ip -j ") {
			t.Errorf("ran %s", c)
		}
	}
}

func TestCheckModeComparesOnly(t *testing.T) {
	b := newBench(t)
	var res applyResult
	b.h.Call("net.apply", `{"model":`+secondary+`,"check":true}`, &res)
	if len(res.Changed) == 0 || res.Changed[0] != StateFile || res.Pending || len(b.w.Files) != 0 || b.r.ran("systemd-run") {
		t.Fatalf("check: %+v", res)
	}
}

func TestStatusShowsSparePortsAndWhy(t *testing.T) {
	b := newBench(t)
	var res statusResult
	b.h.Call("net.status", `{}`, &res)
	why := map[string]string{}
	for _, l := range res.Links {
		if l.Kind == "port" {
			why[l.Name] = l.Reason
		}
		if l.Name == "tap100i0" || l.Name == "lo" {
			t.Errorf("guest or loopback listed: %s", l.Name)
		}
	}
	if why["ens19"] != "" || why["ens20"] != "" || why["enp1s0"] != "the management port" ||
		!strings.Contains(why["ens21"], "Proxmox") || why["ens22"] != "has an address" {
		t.Fatalf("reasons: %v", why)
	}
	if len(res.Management) != 2 || res.AgentDevice != "vmbr1" || res.Pending || !res.DHCPInstalled {
		t.Fatalf("status: %+v", res)
	}
}

func TestHookSetsTheLeaseInItsOwnTable(t *testing.T) {
	b := newBench(t)
	b.files["etc/ananas/net/state.json"] = &fstest.MapFile{Data: []byte(`{"current":{"name":"","exclusive":false,"multichannel":false,"bonds":[],
		"networks":[{"id":"x","device":"vmbr0","address":"192.168.10.230/24"},{"id":"d","device":"ens19","dhcp":true}]}}`)}
	env := map[string]string{"reason": "BOUND", "interface": "ens19", "new_ip_address": "10.1.1.50", "new_subnet_mask": "255.255.255.0",
		"new_routers": "10.1.1.1 10.1.1.2"}
	if err := HookMain(context.Background(), b.d, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ip addr replace 10.1.1.50/24 dev ens19 noprefixroute", "ip rule add from 10.1.1.50 lookup 4201 priority 4201",
		"ip route replace 10.1.1.0/24 dev ens19 src 10.1.1.50 table 4201", "ip route replace default via 10.1.1.1 dev ens19 table 4201"} {
		if !b.r.ran(want) {
			t.Errorf("not run: %s", want)
		}
	}
	for _, e := range []map[string]string{
		{"reason": "BOUND", "interface": "vmbr0", "new_ip_address": "10.1.1.50", "new_subnet_mask": "255.255.255.0"},
		{"reason": "BOUND", "interface": "ens19", "new_ip_address": "10.1.1.50; reboot", "new_subnet_mask": "255.255.255.0"},
		{"reason": "BOUND", "interface": "ens19", "new_ip_address": "10.1.1.50", "new_subnet_mask": "255.0.255.0"},
	} {
		if err := HookMain(context.Background(), b.d, func(k string) string { return e[k] }); err == nil {
			t.Errorf("accepted %v", e)
		}
	}
}

func TestAvahiServiceAnnouncesTimeMachineUnderTheName(t *testing.T) {
	conf := "[global]\n\tfruit:time machine = yes\n[Backups]\n\tpath = /tank/tm\n\tfruit:time machine = yes\n[Docs]\n\tpath = /tank/docs\n[A&B]\n\tfruit:time machine = yes\n"
	tm := TimeMachineShares(conf)
	if strings.Join(tm, ",") != "Backups,A&B" {
		t.Fatalf("shares: %v", tm)
	}
	files := ServiceFiles(Model{Name: "nas", Networks: []Network{{ID: "a", Device: "vmbr0", Address: "192.168.10.230/24"}}}, tm)
	svc := files[AvahiService]
	if !strings.Contains(svc, "<host-name>nas.local</host-name>") || !strings.Contains(svc, "dk0=adVN=Backups,adVF=0x82") ||
		!strings.Contains(svc, "dk1=adVN=A&amp;B,adVF=0x82") || !strings.Contains(files[WSDDDropin], "ExecStart=/usr/sbin/wsdd2 -w -N NAS -H nas\n") {
		t.Fatalf("service: %s\n%s", svc, files[WSDDDropin])
	}
	none := ServiceFiles(Model{}, nil)
	if none[BindConf] != Header || none[AvahiService] != "" || none[MDNSConf] != "" || none[AvahiHosts] != Header || none[WSDDDropin] != "" || none[NFSConf] != "" {
		t.Fatalf("no model: %v", none)
	}
}

func TestLeaseParsing(t *testing.T) {
	if p, ok := lease("10.1.1.50", "255.255.252.0"); !ok || p.String() != "10.1.1.50/22" {
		t.Fatal(p)
	}
	for _, c := range [][2]string{{"10.1.1.50", "255.255.255.255"}, {"x", "255.0.0.0"}, {"224.0.0.1", "255.0.0.0"}, {"10.1.1.1", ""}} {
		if _, ok := lease(c[0], c[1]); ok {
			t.Errorf("accepted %v", c)
		}
	}
}

// withLinks adds interfaces to the bench's host.
func (b *bench) withLinks(extra ...string) {
	b.r.out["ip -j -d link show"] = strings.TrimSuffix(links, "]") + "," + strings.Join(extra, ",") + "]"
}

func model(networks string, bonds string) string {
	return `{"name":"","exclusive":false,"multichannel":false,"bonds":[` + bonds + `],"networks":[` + networks + `]}`
}

// A VLAN interface or a bond that someone else made is never adopted: its sysctls and MTU would change
// and a revert or a removal would delete it.
func TestAnInterfaceOfSomeoneElseIsNeverAdopted(t *testing.T) {
	b := newBench(t)
	b.withLinks(`{"ifname":"vmbr0.20","link_type":"ether","mtu":1500,"operstate":"UP","linkinfo":{"info_kind":"vlan"}}`,
		`{"ifname":"anabond1","link_type":"ether","mtu":1500,"operstate":"DOWN","linkinfo":{"info_kind":"bond"}}`)
	b.files["etc/network/interfaces"] = &fstest.MapFile{Data: append([]byte(nil), append(b.files["etc/network/interfaces"].Data,
		[]byte("iface vmbr0.50 inet static\n\taddress 10.50.0.1/24\n")...)...)}
	for _, m := range []string{
		model(`{"id":"mgmt","device":"vmbr0","vlan":20,"address":"10.20.0.5/24"}`, ""),
		model(`{"id":"b","device":"anabond1","address":"10.1.1.5/24"}`, `{"name":"anabond1","mode":"active-backup","ports":["ens19","ens20"]}`),
		model(`{"id":"p","device":"vmbr0","vlan":50,"address":"10.51.0.5/24"}`, ""),
	} {
		b.h.Fail("net.apply", apply(m), apierr.InvalidParams)
	}
	if b.r.ran("systemd-run") || b.r.ran("ip link") || b.r.ran("sysctl") || len(b.w.Files) != 0 {
		t.Fatalf("a refused model changed something: %v", b.r.calls)
	}

	// Made by anaNAS: the model owns it, so a model that keeps it is accepted and "File exists" is no error.
	own := model(`{"id":"iot","device":"vmbr0","vlan":40,"address":"10.40.0.5/24"}`, "")
	b.h.Call("net.apply", apply(own), nil)
	b.h.Call("net.confirm", `{}`, nil)
	b.withLinks(`{"ifname":"vmbr0.40","link_type":"ether","mtu":1500,"operstate":"UP","linkinfo":{"info_kind":"vlan"}}`)
	b.h.Call("net.apply", apply(model(`{"id":"iot","device":"vmbr0","vlan":40,"address":"10.40.0.5/24"},`+
		`{"id":"lan","device":"vmbr0","address":"192.168.10.230/24"}`, "")), nil)
	b.h.Call("net.confirm", `{}`, nil)
	b.r.exists["ip link add link vmbr0 name vmbr0.40"] = true
	b.r.calls = nil
	if err := Boot(context.Background(), b.d); err != nil || !b.r.ran("ip addr replace 10.40.0.5/24 dev vmbr0.40 noprefixroute") {
		t.Fatalf("boot with its own interface already there: %v %v", err, b.r.calls)
	}
}

// An interface that appears between the check and "ip link add" stops the change, and the revert leaves it alone.
func TestAnInterfaceMadeMeanwhileIsLeftAlone(t *testing.T) {
	b := newBench(t)
	b.r.exists["ip link add link vmbr0 name vmbr0.40"] = true
	_, aerr := b.h.Reg.Invoke(context.Background(), "net.apply",
		reqOf(apply(model(`{"id":"iot","device":"vmbr0","vlan":40,"address":"10.40.0.5/24"}`, ""))))
	if aerr == nil || aerr.Code != apierr.ExecFailed || !strings.Contains(aerr.Message, "put back") {
		t.Fatalf("error: %v", aerr)
	}
	if b.r.ran("ip link del vmbr0.40") || b.r.ran("sysctl -q -w net/ipv4/conf/vmbr0.40") {
		t.Fatalf("touched an interface it did not make: %v", b.r.calls)
	}
	var st State
	_ = json.Unmarshal([]byte(b.w.Files[StateFile]), &st)
	if st.Previous != nil || len(st.Current.Networks) != 0 {
		t.Fatalf("state: %+v", st)
	}
}

// The agent channel is refused when its subnet overlaps the NAS one, not only when it holds an agent address.
func TestASubnetOverlappingTheAgentChannelIsRefused(t *testing.T) {
	b := newBench(t)
	b.r.out["ip -j -4 addr show"] = strings.Replace(addrs, `"10.255.255.1","prefixlen":30`, `"10.255.255.1","prefixlen":24`, 1)
	// 10.255.255.130/26 holds no agent address, but it is inside the agent subnet.
	for _, a := range []string{"10.255.255.130/26", "10.255.0.5/16", "10.0.0.5/8"} {
		b.h.Fail("net.apply", apply(model(`{"id":"x","device":"ens19","address":"`+a+`"}`, "")), apierr.InvalidParams)
	}
	b.h.Call("net.apply", apply(model(`{"id":"x","device":"ens19","address":"10.255.254.5/24"}`, "")), nil)
}

// A DHCP lease that is another link's address, or inside the management or agent subnets, is refused and dropped
// : a rogue server must not route the management or agent traffic out of the NAS port.
func TestHookRefusesALeaseOfTheManagementOrAgentSubnet(t *testing.T) {
	b := newBench(t)
	b.files["etc/ananas/net/state.json"] = &fstest.MapFile{Data: []byte(`{"current":` +
		model(`{"id":"d","device":"ens19","dhcp":true}`, "") + `}`)}
	for _, l := range [][2]string{
		{"192.168.10.200", "255.255.255.0"}, // the management address
		{"192.168.10.77", "255.255.255.0"},  // the management subnet
		{"192.168.7.7", "255.255.0.0"},      // a subnet around it
		{"10.255.255.2", "255.255.255.252"}, // the agent channel
		{"10.255.0.9", "255.255.0.0"},       // around it
		{"10.9.9.1", "255.255.255.0"},       // another link's address
	} {
		b.r.calls = nil
		env := map[string]string{"reason": "RENEW", "interface": "ens19", "new_ip_address": l[0], "new_subnet_mask": l[1],
			"old_ip_address": "10.1.1.50", "old_subnet_mask": "255.255.255.0", "new_routers": "192.168.10.1"}
		err := HookMain(context.Background(), b.d, func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%v accepted: %v", l, err)
		}
		if b.r.ran("ip addr replace") || b.r.ran("ip rule add") || b.r.ran("ip route replace") ||
			!b.r.ran("ip rule del priority 4200") || !b.r.ran("ip addr del 10.1.1.50/24 dev ens19") {
			t.Errorf("%v: %v", l, b.r.calls)
		}
		for _, c := range b.r.calls {
			if strings.HasPrefix(c, "ip addr del") && !strings.HasSuffix(c, "dev ens19") {
				t.Errorf("%v: removed an address of another link: %s", l, c)
			}
		}
	}
}

// net-revert waits for the lock: a confirmation that holds it at the deadline wins, and nothing is reverted.
func TestRevertWaitsForTheLock(t *testing.T) {
	b := newBench(t)
	b.h.Call("net.apply", apply(secondary), nil)
	unlock, err := flock(context.Background(), b.d.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	b.r.calls = nil
	done := make(chan error, 1)
	go func() { done <- Revert(context.Background(), b.d) }()
	select {
	case err := <-done:
		unlock()
		t.Skipf("no file locks here (%v)", err) // only off Linux, where flock is a no-op
	case <-time.After(200 * time.Millisecond):
	}
	if b.r.ran("ip addr del") {
		t.Fatal("reverted while the lock was held")
	}
	if _, err := b.d.confirm(context.Background(), nil); err != nil { // as net.confirm does, holding the lock
		t.Fatal(err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var st State
	_ = json.Unmarshal([]byte(b.w.Files[StateFile]), &st)
	if b.r.ran("ip addr del") || len(st.Current.Networks) != 1 || st.Previous != nil {
		t.Fatalf("the confirmed change was reverted: %+v %v", st, b.r.calls)
	}
}

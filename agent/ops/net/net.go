// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

const (
	// StateFile holds the applied model and, while a change waits for confirmation, the one before it.
	StateFile = "/etc/ananas/net/state.json"
	// RevertUnit is the transient timer that puts the previous model back unless net.confirm stops it.
	RevertUnit = "ananas-net-revert"
	// LockFile serialises the changes of the state: the operations of the agent, the timer (net-revert) and
	// net-boot are separate processes.
	LockFile = "/run/ananas-net.lock"
	agentBin = "/opt/ananas/bin/ananas-agent"
)

// State is what StateFile holds.
type State struct {
	Current  Model      `json:"current"`
	Previous *Model     `json:"previous,omitempty"`
	RevertAt *time.Time `json:"revert_at,omitempty"`
}

// Deps are the dependencies of the family.
type Deps struct {
	Sys sysexec.System
	// AgentDevice is the bridge of the agent channel (bind_device of the configuration).
	AgentDevice string
	// Probe reports whether another host answers ARP for the address on the link.
	Probe func(ctx context.Context, link string, a netip.Addr) (bool, error)
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
	// LockPath is the lock file; "" is LockFile.
	LockPath string
}

func (d *Deps) defaults() {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Sleep == nil {
		d.Sleep = func(ctx context.Context, t time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(t):
				return nil
			}
		}
	}
	if d.Probe == nil {
		d.Probe = ARPProbe
	}
	if d.LockPath == "" {
		d.LockPath = LockFile
	}
}

// locked runs h holding the lock of the state, so a change, a confirmation and the timer never interleave.
func (d Deps) locked(h registry.Handler) registry.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		unlock, err := flock(ctx, d.LockPath)
		if err != nil {
			return nil, apierr.New(apierr.Internal, "cannot lock the network state")
		}
		defer unlock()
		return h(ctx, raw)
	}
}

// Ops returns the operations of the family.
func Ops(d Deps) []registry.Op {
	d.defaults()
	return []registry.Op{
		{Name: "net.status", Handler: d.status},
		{Name: "net.apply", Handler: d.locked(d.apply)},
		{Name: "net.confirm", Handler: d.locked(d.confirm)},
		{Name: "net.revert", Handler: d.locked(d.revertOp)},
	}
}

// ---- state ----

func (d Deps) load() (State, error) {
	var st State
	data, err := sysexec.ReadFile(d.Sys.Files, StateFile, 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, apierr.New(apierr.Internal, "cannot read the network state")
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return st, apierr.New(apierr.Internal, "the network state is damaged")
	}
	return st, nil
}

func (d Deps) save(st State) error {
	data, _ := json.MarshalIndent(st, "", "  ")
	if err := d.Sys.Write.WriteFile(StateFile, append(data, '\n'), 0o600); err != nil {
		return apierr.New(apierr.Internal, "cannot save the network state")
	}
	return nil
}

// ---- facts ----

type ipLink struct {
	Name     string `json:"ifname"`
	LinkType string `json:"link_type"`
	MTU      int    `json:"mtu"`
	Master   string `json:"master"`
	State    string `json:"operstate"`
	MAC      string `json:"address"`
	Info     struct {
		Kind string `json:"info_kind"`
		Data struct {
			VLANFiltering int `json:"vlan_filtering"`
		} `json:"info_data"`
	} `json:"linkinfo"`
}

type ipAddr struct {
	Name  string `json:"ifname"`
	Addrs []struct {
		Local  string `json:"local"`
		Prefix int    `json:"prefixlen"`
		Scope  string `json:"scope"`
	} `json:"addr_info"`
}

func (d Deps) ipJSON(ctx context.Context, out any, args ...string) error {
	res, err := d.Sys.Exec.Run(ctx, "ip", append([]string{"-j"}, args...)...)
	if errors.Is(err, sysexec.ErrNotInstalled) {
		return apierr.New(apierr.NotInstalled, "ip (iproute2) is not installed")
	}
	if err != nil {
		return apierr.New(apierr.ExecFailed, "ip %s failed", args[0])
	}
	if len(bytes.TrimSpace(res.Stdout)) == 0 {
		return nil
	}
	if err := json.Unmarshal(res.Stdout, out); err != nil {
		return apierr.New(apierr.ExecFailed, "unexpected output of ip %s", args[0])
	}
	return nil
}

type hostView struct {
	Facts
	links []ipLink
	addrs map[string][]string
}

func (d Deps) facts(ctx context.Context) (hostView, error) {
	var links []ipLink
	var addrs []ipAddr
	var routes []struct {
		Dev string `json:"dev"`
	}
	if err := d.ipJSON(ctx, &links, "-d", "link", "show"); err != nil {
		return hostView{}, err
	}
	if err := d.ipJSON(ctx, &addrs, "-4", "addr", "show"); err != nil {
		return hostView{}, err
	}
	if err := d.ipJSON(ctx, &routes, "-4", "route", "show", "default"); err != nil {
		return hostView{}, err
	}
	v := hostView{Facts: Facts{Links: map[string]LinkFact{}, Management: map[string]bool{}, Used: map[string]string{},
		AgentDevice: d.AgentDevice, Addresses: map[netip.Addr]string{}, Subnets: map[string][]netip.Prefix{}}, links: links, addrs: map[string][]string{}}
	for _, r := range routes {
		v.Management[r.Dev] = true
	}
	for _, l := range links {
		kind := l.Info.Kind
		switch {
		case kind == "bridge" || kind == "bond" || kind == "vlan":
		case kind == "" && l.LinkType == "ether":
			kind = "other"
			if _, err := fs.Stat(d.Sys.Files, "sys/class/net/"+l.Name+"/device"); err == nil {
				kind = "port"
			}
		default:
			kind = "other"
		}
		v.Links[l.Name] = LinkFact{Kind: kind, Master: l.Master, MTU: l.MTU, VLANFiltering: l.Info.Data.VLANFiltering == 1}
	}
	for _, a := range addrs {
		for _, ai := range a.Addrs {
			ad, err := netip.ParseAddr(ai.Local)
			if err != nil {
				continue
			}
			v.Addresses[ad] = a.Name
			if p, err := ad.Prefix(ai.Prefix); err == nil && ad.Is4() {
				v.Subnets[a.Name] = append(v.Subnets[a.Name], p)
			}
			v.addrs[a.Name] = append(v.addrs[a.Name], fmt.Sprintf("%s/%d", ai.Local, ai.Prefix))
			if ai.Scope == "global" {
				lf := v.Links[a.Name]
				lf.Global++
				v.Links[a.Name] = lf
			}
		}
	}
	// A bridge port of the management bridge is the management port too.
	for name, l := range v.Links {
		if l.Master != "" && v.Management[l.Master] && l.Kind == "port" {
			v.Management[name] = true
		}
	}
	for name, why := range d.pveUses() {
		v.Used[name] = why
	}
	return v, nil
}

// pveUses lists the interfaces the Proxmox (ifupdown) configuration names, the pending one included.
func (d Deps) pveUses() map[string]string {
	out := map[string]string{}
	files := []string{"etc/network/interfaces", "etc/network/interfaces.new"}
	if ents, err := fs.ReadDir(d.Sys.Files, "etc/network/interfaces.d"); err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				files = append(files, "etc/network/interfaces.d/"+e.Name())
			}
		}
	}
	for _, f := range files {
		data, err := sysexec.ReadFile(d.Sys.Files, f, 1<<20)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			fl := strings.Fields(line)
			if len(fl) < 2 {
				continue
			}
			switch fl[0] {
			case "iface":
				name, _, _ := strings.Cut(fl[1], ".")
				if strings.Contains(fl[1], ".") || len(fl) < 4 || fl[3] != "manual" {
					out[name] = "iface " + fl[1]
					out[fl[1]] = "iface " + fl[1]
				}
			case "bridge-ports", "bridge_ports", "bond-slaves", "bond_slaves", "slaves", "vlan-raw-device", "bond-primary":
				for _, p := range fl[1:] {
					out[p] = fl[0]
				}
			}
		}
	}
	return out
}

// ---- net.status ----

type linkStatus struct {
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	MAC       string   `json:"mac"`
	State     string   `json:"state"`
	MTU       int      `json:"mtu"`
	Master    string   `json:"master,omitempty"`
	Addresses []string `json:"addresses"`
	Spare     bool     `json:"spare"`
	Reason    string   `json:"reason,omitempty"`
}

type statusResult struct {
	Links         []linkStatus `json:"links"`
	Management    []string     `json:"management"`
	AgentDevice   string       `json:"agent_device"`
	Model         Model        `json:"model"`
	Pending       bool         `json:"pending"`
	RevertAt      *time.Time   `json:"revert_at,omitempty"`
	DHCPInstalled bool         `json:"dhcp_installed"`
}

func (d Deps) status(ctx context.Context, _ json.RawMessage) (any, error) {
	st, err := d.load()
	if err != nil {
		return nil, err
	}
	v, err := d.facts(ctx)
	if err != nil {
		return nil, err
	}
	ours := st.Current.Owned(v.Facts)
	res := statusResult{Links: []linkStatus{}, Management: []string{}, AgentDevice: d.AgentDevice, Model: normal(st.Current),
		Pending: st.Previous != nil, RevertAt: st.RevertAt}
	if _, err := fs.Stat(d.Sys.Files, "usr/sbin/dhclient"); err == nil {
		res.DHCPInstalled = true
	}
	for _, l := range v.links {
		f := v.Links[l.Name]
		if f.Kind == "other" && l.Name != "lo" && !strings.HasPrefix(l.Name, "anabond") {
			// veth, tap and firewall bridges of the guests: not shown
			if l.LinkType != "ether" || strings.HasPrefix(l.Name, "veth") || strings.HasPrefix(l.Name, "tap") || strings.HasPrefix(l.Name, "fw") {
				continue
			}
		}
		if l.Name == "lo" {
			continue
		}
		ls := linkStatus{Name: l.Name, Kind: f.Kind, MAC: l.MAC, State: strings.ToLower(l.State), MTU: l.MTU, Master: l.Master,
			Addresses: append([]string{}, v.addrs[l.Name]...)}
		if f.Kind == "port" {
			ls.Reason = v.Spare(l.Name, ours)
			ls.Spare = ls.Reason == ""
		}
		res.Links = append(res.Links, ls)
	}
	for m := range v.Management {
		res.Management = append(res.Management, m)
	}
	slices.Sort(res.Management)
	return res, nil
}

// normal gives empty lists instead of null, as the result schema wants.
func normal(m Model) Model {
	if m.Bonds == nil {
		m.Bonds = []Bond{}
	}
	if m.Networks == nil {
		m.Networks = []Network{}
	}
	for i := range m.Bonds {
		if m.Bonds[i].Ports == nil {
			m.Bonds[i].Ports = []string{}
		}
	}
	return m
}

// ---- net.apply ----

type applyParams struct {
	Model          Model `json:"model"`
	ConfirmSeconds int   `json:"confirm_seconds"`
	Check          bool  `json:"check"`
}

type applyResult struct {
	Changed  []string   `json:"changed"`
	Pending  bool       `json:"pending"`
	RevertAt *time.Time `json:"revert_at,omitempty"`
	// Leases are the addresses the DHCP networks received, by link.
	Leases map[string]string `json:"leases"`
}

func (d Deps) apply(ctx context.Context, raw json.RawMessage) (any, error) {
	p := applyParams{ConfirmSeconds: 120}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, bad("invalid parameters")
	}
	if p.ConfirmSeconds < 30 || p.ConfirmSeconds > 900 {
		return nil, bad("the confirmation time is 30 to 900 seconds")
	}
	m := normal(p.Model)
	st, err := d.load()
	if err != nil {
		return nil, err
	}
	if st.Previous != nil && !p.Check {
		return nil, apierr.New(apierr.Busy, "a network change waits for confirmation: confirm or revert it first")
	}
	v, err := d.facts(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.Validate(v.Facts, st.Current); err != nil {
		return nil, err
	}
	cur := normal(st.Current)
	files, err := d.serviceFiles(m)
	if err != nil {
		return nil, err
	}
	res := applyResult{Changed: d.changedFiles(files), Leases: map[string]string{}}
	same := sameModel(cur, m)
	if !same {
		res.Changed = append([]string{StateFile}, res.Changed...)
	}
	if p.Check || len(res.Changed) == 0 {
		return res, nil
	}
	if m.hasDHCP() {
		if _, err := fs.Stat(d.Sys.Files, "usr/sbin/dhclient"); err != nil {
			return nil, apierr.New(apierr.NotInstalled, "DHCP needs dhclient on the host (package isc-dhcp-client)")
		}
	}
	for _, n := range m.Networks {
		pr, err := netip.ParsePrefix(n.Address)
		if err != nil {
			continue
		}
		if _, onHost := v.Addresses[pr.Addr()]; onHost {
			continue // ours already (Validate refused anyone else's)
		}
		probeLink := n.Device
		if n.VLAN > 0 || v.Links[n.Device].Kind != "bridge" && !v.Management[n.Device] {
			probeLink = "" // the link does not exist yet or is down: probed after it is up
		}
		if probeLink != "" {
			if used, err := d.Probe(ctx, probeLink, pr.Addr()); err != nil {
				return nil, apierr.New(apierr.ExecFailed, "cannot check that %s is free: %v", pr.Addr(), err)
			} else if used {
				return nil, apierr.New(apierr.AlreadyExists, "%s is already used by another device on the network", pr.Addr())
			}
		}
	}
	if same {
		// Only the service files differ (drift): write them, no confirmation needed.
		return res, d.writeServices(ctx, files)
	}
	at := d.Now().Add(time.Duration(p.ConfirmSeconds) * time.Second).UTC().Truncate(time.Second)
	prev := cur
	st = State{Current: m, Previous: &prev, RevertAt: &at}
	if err := d.save(st); err != nil {
		return nil, err
	}
	// The timer is armed before anything changes: a crash halfway still reverts.
	_, _ = d.Sys.Exec.Run(ctx, "systemctl", "reset-failed", RevertUnit+".timer", RevertUnit+".service")
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "systemd-run", "--unit="+RevertUnit, "--on-active="+strconv.Itoa(p.ConfirmSeconds),
		"--timer-property=AccuracySec=1s", agentBin, "net-revert"); err != nil {
		_ = d.save(State{Current: prev})
		return nil, err
	}
	fail := func(cause error) (any, error) {
		var fl *foreignLink
		keep := map[string]bool{}
		if errors.As(cause, &fl) {
			keep[fl.link] = true // not ours: the revert must not delete it
		}
		_ = d.revert(ctx, keep)
		return nil, apierr.New(apierr.ExecFailed, "%s; the previous network configuration was put back", strings.TrimPrefix(cause.Error(), "exec_failed: "))
	}
	if err := d.run(ctx, Plan(cur, v.Facts), Plan(m, v.Facts), cur.Links(), nil); err != nil {
		return fail(err)
	}
	if err := d.check(ctx, m, v, res.Leases); err != nil {
		return fail(err)
	}
	if err := d.writeServices(ctx, files); err != nil {
		return fail(err)
	}
	res.Pending, res.RevertAt = true, &at
	return res, nil
}

func sameModel(a, b Model) bool {
	x, _ := json.Marshal(normal(a))
	y, _ := json.Marshal(normal(b))
	return bytes.Equal(x, y)
}

// run removes the steps of old that new lacks (in reverse) and adds the steps of new that old lacks. own are the
// interfaces the models on the host made (Model.Links): only those may already exist when a step makes them. keep
// are interfaces found to belong to someone else: the removal of old leaves them alone.
func (d Deps) run(ctx context.Context, old, new []Step, own, keep map[string]bool) error {
	keys := func(s []Step) map[string]bool {
		m := map[string]bool{}
		for _, x := range s {
			m[x.Key] = true
		}
		return m
	}
	ok, nk := keys(old), keys(new)
	for i := len(old) - 1; i >= 0; i-- {
		if !nk[old[i].Key] && !(old[i].Creates != "" && keep[old[i].Creates]) {
			for _, c := range old[i].Del {
				_ = d.cmd(ctx, c, false)
			}
		}
	}
	for _, s := range new {
		if ok[s.Key] {
			continue
		}
		for _, c := range s.Add {
			if err := d.cmd(ctx, c, s.Creates != "" && own[s.Creates]); err != nil {
				if s.Creates != "" && strings.Contains(err.Error(), "File exists") {
					return &foreignLink{s.Creates, err}
				}
				return err
			}
		}
	}
	return nil
}

// cmd runs one command of a step. mayExist lets "ip link add" find its interface already there, which is true
// only of an interface a model of anaNAS made (a restart of ananas-net.service, a removal that failed); any
// other "File exists" is an error, so an interface of someone else is never adopted.
func (d Deps) cmd(ctx context.Context, c []string, mayExist bool) error {
	name, optional := strings.CutPrefix(c[0], "-")
	_, err := sysexec.Op(ctx, d.Sys.Exec, name, c[1:]...)
	if err != nil && !optional && !(mayExist && name == "ip" && len(c) > 2 && c[1] == "link" && c[2] == "add" &&
		strings.Contains(err.Error(), "File exists")) {
		return err
	}
	return nil
}

// foreignLink is an "ip link add" that found the interface made by someone else since the model was checked.
type foreignLink struct {
	link string
	err  error
}

func (e *foreignLink) Error() string { return e.err.Error() }

// both are the interfaces of two models.
func both(a, b Model) map[string]bool {
	out := a.Links()
	for l := range b.Links() {
		out[l] = true
	}
	return out
}

// check waits for the DHCP leases, makes sure the new addresses are free and that each check target answers,
// with a full-size packet that may not be fragmented when the MTU is jumbo.
func (d Deps) check(ctx context.Context, m Model, before hostView, leases map[string]string) error {
	for _, n := range m.Networks {
		link := n.Link()
		src := ""
		if n.DHCP {
			for i := 0; i < 30 && src == ""; i++ {
				var addrs []ipAddr
				if err := d.ipJSON(ctx, &addrs, "-4", "addr", "show", "dev", link); err == nil {
					for _, a := range addrs {
						for _, ai := range a.Addrs {
							if ai.Scope == "global" {
								src = ai.Local
								leases[link] = fmt.Sprintf("%s/%d", ai.Local, ai.Prefix)
							}
						}
					}
				}
				if src == "" {
					if err := d.Sleep(ctx, time.Second); err != nil {
						return err
					}
				}
			}
			if src == "" {
				return fmt.Errorf("%s received no DHCP address in 30 seconds", link)
			}
		} else {
			pr := netip.MustParsePrefix(n.Address)
			src = pr.Addr().String()
			if _, had := before.Addresses[pr.Addr()]; !had && (n.VLAN > 0 || before.Links[n.Device].Kind != "bridge" && !before.Management[n.Device]) {
				// A new link: probed now that it is up (the kernel does not answer ARP for an address of its own
				// on the probing link, so only another device can).
				if used, err := d.Probe(ctx, link, pr.Addr()); err != nil {
					return fmt.Errorf("cannot check that %s is free: %v", src, err)
				} else if used {
					return fmt.Errorf("%s is already used by another device on the network", src)
				}
			}
		}
		if n.CheckTarget == "" {
			continue
		}
		args := []string{"-n", "-q", "-c", "3", "-W", "2", "-I", src}
		if n.MTU > 1500 {
			args = append(args, "-M", "do", "-s", strconv.Itoa(n.MTU-28))
		}
		if _, err := d.Sys.Exec.Run(sysexec.WithTimeout(ctx, 20*time.Second), "ping", append(args, n.CheckTarget)...); err != nil {
			if n.MTU > 1500 {
				return fmt.Errorf("%s does not answer packets of %d bytes from %s: the path does not carry the MTU", n.CheckTarget, n.MTU, src)
			}
			return fmt.Errorf("%s does not answer from %s", n.CheckTarget, src)
		}
	}
	return nil
}

// ---- confirm and revert ----

func (d Deps) confirm(ctx context.Context, _ json.RawMessage) (any, error) {
	st, err := d.load()
	if err != nil {
		return nil, err
	}
	if st.Previous == nil {
		return map[string]bool{"confirmed": false}, nil
	}
	if err := d.save(State{Current: st.Current}); err != nil {
		return nil, err
	}
	_, _ = d.Sys.Exec.Run(ctx, "systemctl", "stop", RevertUnit+".timer")
	return map[string]bool{"confirmed": true}, nil
}

func (d Deps) revertOp(ctx context.Context, _ json.RawMessage) (any, error) {
	st, err := d.load()
	if err != nil {
		return nil, err
	}
	if st.Previous == nil {
		return map[string]bool{"reverted": false}, nil
	}
	if err := d.revert(ctx, nil); err != nil {
		return nil, err
	}
	return map[string]bool{"reverted": true}, nil
}

// revert puts the previous model back: the timer, net.revert and a failed check all end here.
func (d Deps) revert(ctx context.Context, keep map[string]bool) error {
	st, err := d.load()
	if err != nil || st.Previous == nil {
		return err
	}
	prev := normal(*st.Previous)
	v, err := d.facts(ctx)
	if err != nil {
		return err
	}
	// Removal never stops halfway; an add that fails is reported but the state is still the previous one.
	runErr := d.run(ctx, Plan(st.Current, v.Facts), Plan(prev, v.Facts), both(st.Current, prev), keep)
	if err := d.save(State{Current: prev}); err != nil {
		return err
	}
	_, _ = d.Sys.Exec.Run(ctx, "systemctl", "stop", RevertUnit+".timer")
	files, err := d.serviceFiles(prev)
	if err == nil {
		err = d.writeServices(ctx, files)
	}
	return errors.Join(runErr, err)
}

// Revert is the command net-revert, run by the timer. It waits for the lock, so a net.confirm that arrives at the
// deadline either ends first (and there is nothing left to revert) or finds the change reverted.
func Revert(ctx context.Context, d Deps) error {
	d.defaults()
	unlock, err := flock(ctx, d.LockPath)
	if err != nil {
		return err
	}
	defer unlock()
	return d.revert(ctx, nil)
}

// Boot is the command net-boot, run by ananas-net.service before the file services start: a change still
// waiting for confirmation is dropped (the timer did not survive the reboot), then the model is applied.
func Boot(ctx context.Context, d Deps) error {
	d.defaults()
	unlock, err := flock(ctx, d.LockPath)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := d.load()
	if err != nil {
		return err
	}
	if st.Previous != nil {
		st = State{Current: normal(*st.Previous)}
		if err := d.save(st); err != nil {
			return err
		}
	}
	v, err := d.facts(ctx)
	if err != nil {
		return err
	}
	runErr := d.run(ctx, nil, Plan(st.Current, v.Facts), st.Current.Links(), nil)
	files, err := d.serviceFiles(st.Current)
	if err == nil {
		err = d.writeServices(ctx, files)
	}
	return errors.Join(runErr, err)
}

// Publish writes the service files of the applied model again; smb.config.apply calls it, since the Time
// Machine records of the NAS name follow the shares.
func Publish(ctx context.Context, sys sysexec.System) error {
	d := Deps{Sys: sys}
	st, err := d.load()
	if err != nil {
		return err
	}
	files, err := d.serviceFiles(st.Current)
	if err != nil {
		return err
	}
	return d.writeServices(ctx, files)
}

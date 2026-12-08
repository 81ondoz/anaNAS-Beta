// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// The files that bind the file services and discovery to the NAS networks and name. smb.conf includes
// BindConf, so Samba, Time Machine (vfs_fruit) and wsdd2 (which reads the NetBIOS name through testparm) follow.
const (
	BindConf     = "/etc/ananas/samba/bind.conf"
	NFSConf      = "/etc/nfs.conf.d/ananas.conf"
	AvahiHosts   = "/etc/avahi/hosts"
	AvahiService = "/etc/avahi/services/ananas-smb.service"
	WSDDDropin   = "/etc/systemd/system/wsdd2.service.d/ananas.conf"
	avahiBackup  = "/etc/ananas/backup/avahi-hosts"
	smbConf      = "/etc/samba/smb.conf"
	// Header starts every file written here.
	Header = "# Managed by anaNAS (System > Network). Do not edit: changes are overwritten.\n"
)

// ServiceFiles renders the files of the model; tm are the Time Machine shares. An empty content means the
// file is removed (BindConf is kept with the header only). AvahiHosts is no longer used (Avahi refuses a
// second name for the host's own addresses): a file of ours is emptied, the package's is left alone.
func ServiceFiles(m Model, tm []string) map[string]string {
	files := map[string]string{BindConf: Header, NFSConf: "", AvahiHosts: Header, AvahiService: "", WSDDDropin: "", MDNSConf: ""}
	addrs := m.Addresses()
	var b strings.Builder
	b.WriteString(Header)
	if m.Name != "" {
		b.WriteString("\tnetbios name = " + strings.ToUpper(m.Name) + "\n")
		// smbd would announce the host's own mDNS name, which resolves to the management address too.
		b.WriteString("\tmulticast dns register = no\n")
	}
	if m.Exclusive {
		listen := []string{"127.0.0.1"}
		for _, n := range m.Networks {
			if n.DHCP {
				listen = append(listen, n.Link()) // Samba takes an interface name for all its addresses
			}
		}
		b.WriteString("\tinterfaces = " + strings.Join(append(listen, addrs...), " ") + "\n\tbind interfaces only = yes\n")
		if !m.hasDHCP() {
			// shortcut: a DHCP address is not known in advance, so NFS keeps listening everywhere with one;
			// the exports still admit only their clients.
			files[NFSConf] = Header + "[nfsd]\nhost = " + strings.Join(addrs, ",") + "\n"
		}
	}
	if m.Multichannel {
		b.WriteString("\tserver multi channel support = yes\n")
	}
	files[BindConf] = b.String()
	if m.Name == "" {
		return files
	}
	if c, ok := mdnsConfig(m); ok {
		data, _ := json.MarshalIndent(c, "", "  ")
		files[MDNSConf] = string(data) + "\n"
		// The services point at <name>.local, which ananas-mdns answers with the NAS address of each link.
		files[AvahiService] = avahiService(m.Name, tm)
	}
	// -w: WSD only. wsdd2's LLMNR would answer for the name with every address of the link (the management
	// address too); ananas-mdns answers LLMNR with the NAS address alone.
	args := "/usr/sbin/wsdd2 -w -N " + strings.ToUpper(m.Name) + " -H " + m.Name
	if links := m.links(); m.Exclusive && len(links) == 1 {
		args += " -i " + links[0]
	}
	files[WSDDDropin] = Header + "[Service]\nExecStart=\nExecStart=" + args + "\n"
	return files
}

func (m Model) links() []string {
	var out []string
	for _, n := range m.Networks {
		if !slices.Contains(out, n.Link()) {
			out = append(out, n.Link())
		}
	}
	return out
}

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// avahiService announces SMB, the device model and the Time Machine shares under the NAS name, whose address
// record is in AvahiHosts.
func avahiService(name string, tm []string) string {
	host := esc(name) + ".local"
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" standalone=\"no\"?>\n<!DOCTYPE service-group SYSTEM \"avahi-service.dtd\">\n")
	b.WriteString("<!-- " + strings.TrimSpace(strings.TrimPrefix(Header, "#")) + " -->\n<service-group>\n")
	b.WriteString("  <name replace-wildcards=\"no\">" + esc(name) + "</name>\n")
	b.WriteString("  <service><type>_smb._tcp</type><port>445</port><host-name>" + host + "</host-name></service>\n")
	b.WriteString("  <service><type>_device-info._tcp</type><port>0</port><txt-record>model=MacSamba</txt-record></service>\n")
	if len(tm) > 0 {
		b.WriteString("  <service><type>_adisk._tcp</type><port>9</port><host-name>" + host + "</host-name>\n")
		b.WriteString("    <txt-record>sys=waMa=0,adVF=0x100</txt-record>\n")
		for i, s := range tm {
			b.WriteString("    <txt-record>dk" + strconv.Itoa(i) + "=adVN=" + esc(s) + ",adVF=0x82</txt-record>\n")
		}
		b.WriteString("  </service>\n")
	}
	b.WriteString("</service-group>\n")
	return b.String()
}

// TimeMachineShares lists the shares of a generated smb.conf that are Time Machine destinations.
func TimeMachineShares(conf string) []string {
	var out []string
	section := ""
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "fruit:time machine" && strings.TrimSpace(v) == "yes" &&
			section != "" && section != "global" {
			out = append(out, section)
		}
	}
	if len(out) > 10 {
		out = out[:10] // dk0 to dk9
	}
	return out
}

func (d Deps) serviceFiles(m Model) (map[string]string, error) {
	conf, _ := sysexec.ReadFile(d.Sys.Files, smbConf, 4<<20)
	return ServiceFiles(m, TimeMachineShares(string(conf))), nil
}

// changedFiles lists the files whose content on the host differs from the rendered one.
func (d Deps) changedFiles(files map[string]string) []string {
	out := []string{}
	for _, f := range sortedKeys(files) {
		cur, err := sysexec.ReadFile(d.Sys.Files, f, 1<<20)
		exists := err == nil
		if files[f] == "" && !exists {
			continue
		}
		if f == AvahiHosts && files[f] == Header && exists && !strings.HasPrefix(string(cur), Header) {
			continue // no NAS name: the package file stays as it is
		}
		if !exists || string(cur) != files[f] {
			out = append(out, f)
		}
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// writeServices writes the changed files and restarts what reads them, if it runs.
func (d Deps) writeServices(ctx context.Context, files map[string]string) error {
	changed := d.changedFiles(files)
	if len(changed) == 0 {
		return nil
	}
	if old, err := sysexec.ReadFile(d.Sys.Files, AvahiHosts, 1<<20); err == nil && !strings.HasPrefix(string(old), Header) {
		if _, err := fs.Stat(d.Sys.Files, strings.TrimPrefix(avahiBackup, "/")); err != nil {
			_ = d.Sys.Write.WriteFile(avahiBackup, old, 0o600)
		}
	}
	for _, f := range changed {
		var err error
		if files[f] == "" {
			err = d.Sys.Write.Remove(f)
		} else {
			err = d.Sys.Write.WriteFile(f, []byte(files[f]), 0o644)
		}
		if err != nil {
			return apierr.New(apierr.Internal, "cannot write %s", f)
		}
	}
	sc := func(args ...string) { _, _ = sysexec.Op(ctx, d.Sys.Exec, "systemctl", args...) }
	if slices.Contains(changed, WSDDDropin) {
		sc("daemon-reload")
	}
	if slices.Contains(changed, BindConf) {
		sc("try-restart", "smbd.service") // wsdd2 is part of smbd
	} else if slices.Contains(changed, WSDDDropin) {
		sc("try-restart", "wsdd2.service")
	}
	if slices.Contains(changed, NFSConf) {
		sc("try-restart", "nfs-server.service")
	}
	if slices.Contains(changed, MDNSConf) {
		if files[MDNSConf] == "" {
			sc("stop", MDNSUnit)
		} else {
			sc("restart", MDNSUnit)
		}
	}
	if slices.Contains(changed, AvahiHosts) || slices.Contains(changed, AvahiService) {
		sc("try-reload-or-restart", "avahi-daemon.service")
	}
	return nil
}

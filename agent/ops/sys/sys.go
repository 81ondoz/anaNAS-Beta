// SPDX-License-Identifier: AGPL-3.0-only

// Package sys implements the "sys" family: host information, services, metrics, sensors, logs and the UPS.
package sys

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/zfs"
	"github.com/81ondoz/ananas/agent/proto"
)

const maxProcFile = 4 << 20

// Deps are the dependencies of the family.
type Deps struct {
	Sys          sysexec.System
	Pools        *validate.Pools
	AgentVersion string
	// AuditLog is the path of the agent audit log, read by sys.logs.read.
	AuditLog string
	// Now and Sleep are replaced in tests; nil means the real clock.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

// Ops returns the operations of the family.
func Ops(d Deps) []registry.Op {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Sleep == nil {
		d.Sleep = sleep
	}
	return []registry.Op{
		{Name: "sys.info", Handler: d.info},
		{Name: "sys.services.status", Handler: d.servicesStatus},
		{Name: "sys.metrics.stream", Stream: d.metricsStream},
		{Name: "sys.sensors", Handler: d.sensors},
		{Name: "sys.logs.read", Handler: d.logsRead},
		{Name: "sys.nut.status", Handler: d.nutStatus},
		// A remote NUT server password may be in the model: never audited.
		{Name: "sys.nut.apply", Handler: d.nutApply, Sensitive: true},
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (d Deps) read(name string) (string, error) {
	data, err := sysexec.ReadFile(d.Sys.Files, name, maxProcFile)
	return string(data), err
}

// readOpt returns "" when the file cannot be read.
func (d Deps) readOpt(name string) string {
	s, _ := d.read(name)
	return s
}

// ---- sys.info ----

type osInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type cpuInfo struct {
	Model       string `json:"model"`
	LogicalCPUs int    `json:"logical_cpus"`
}

type infoResult struct {
	Hostname         string   `json:"hostname"`
	Kernel           string   `json:"kernel"`
	OS               osInfo   `json:"os"`
	UptimeSeconds    uint64   `json:"uptime_seconds"`
	CPU              cpuInfo  `json:"cpu"`
	MemoryTotalBytes uint64   `json:"memory_total_bytes"`
	ZFSVersion       *string  `json:"zfs_version"`
	PVEVersion       *string  `json:"pve_version"`
	AgentVersion     string   `json:"agent_version"`
	ContractVersion  string   `json:"contract_version"`
	NASPools         []string `json:"nas_pools"`
	NASRoots         []string `json:"nas_roots"`
	System           sysRoot  `json:"system"`
}

// sysRoot says where the running system lives (contract 1.11,).
type sysRoot struct {
	RootFS      string  `json:"root_fs"`
	RootDataset *string `json:"root_dataset"`
}

var pveVersionRe = regexp.MustCompile(`^pve-manager/([0-9][0-9A-Za-z.~+-]*)`)

func (d Deps) info(ctx context.Context, _ json.RawMessage) (any, error) {
	hostname, err := d.read("proc/sys/kernel/hostname")
	if err != nil {
		return nil, apierr.New(apierr.Internal, "cannot read the host name")
	}
	res := infoResult{
		Hostname:        strings.TrimSpace(hostname),
		Kernel:          strings.TrimSpace(d.readOpt("proc/sys/kernel/osrelease")),
		AgentVersion:    d.AgentVersion,
		ContractVersion: proto.ContractVersion,
		NASPools:        d.Pools.Names(),
		NASRoots:        d.Pools.Roots(),
	}
	rootFS, rootDS := zfs.SystemRoot(d.Sys.Files)
	res.System.RootFS = rootFS
	if rootDS != "" {
		res.System.RootDataset = &rootDS
	}
	osr := parseOSRelease(d.readOpt("etc/os-release"))
	res.OS = osInfo{Name: osr["NAME"], Version: osr["VERSION_ID"]}
	if f := strings.Fields(d.readOpt("proc/uptime")); len(f) > 0 {
		if up, err := strconv.ParseFloat(f[0], 64); err == nil && up >= 0 {
			res.UptimeSeconds = uint64(up)
		}
	}
	res.CPU = parseCPUInfo(d.readOpt("proc/cpuinfo"))
	res.MemoryTotalBytes = parseMemInfo(d.readOpt("proc/meminfo"))["MemTotal"]
	if v := strings.TrimSpace(d.readOpt("sys/module/zfs/version")); v != "" {
		res.ZFSVersion = &v
	}

	out, err := d.Sys.Exec.Run(ctx, "pveversion")
	switch {
	case err == nil:
		if m := pveVersionRe.FindStringSubmatch(strings.TrimSpace(string(out.Stdout))); m != nil {
			res.PVEVersion = &m[1]
		}
	case errors.Is(err, sysexec.ErrNotInstalled):
		// Not a Proxmox VE host (the test VM): pve_version stays null.
	default:
		return nil, apierr.New(apierr.ExecFailed, "pveversion failed")
	}
	return res, nil
}

// parseOSRelease parses the KEY=value lines of /etc/os-release.
func parseOSRelease(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		out[k] = strings.Trim(v, `"'`)
	}
	return out
}

func parseCPUInfo(s string) cpuInfo {
	var c cpuInfo
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "processor":
			c.LogicalCPUs++
		case "model name":
			if c.Model == "" {
				c.Model = strings.TrimSpace(v)
			}
		}
	}
	return c
}

// parseMemInfo returns the fields of /proc/meminfo in bytes.
func parseMemInfo(s string) map[string]uint64 {
	out := map[string]uint64{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			n *= 1024
		}
		out[k] = n
	}
	return out
}

// ---- sys.services.status ----

// Services maps the names of the contract to systemd units. It is the only source of unit names: a caller
// can never make the agent query an arbitrary unit.
var Services = []struct{ Name, Unit string }{
	{"smbd", "smbd.service"},
	{"nmbd", "nmbd.service"},
	{"nfs-server", "nfs-server.service"},
	{"wsdd2", "wsdd2.service"},
	{"avahi-daemon", "avahi-daemon.service"},
	{"nut-monitor", "nut-monitor.service"},
	{"usbmuxd", "usbmuxd.service"},
}

type servicesParams struct {
	Services []string `json:"services"`
}

type serviceStatus struct {
	Name          string `json:"name"`
	Unit          string `json:"unit"`
	Installed     bool   `json:"installed"`
	LoadState     string `json:"load_state"`
	ActiveState   string `json:"active_state"`
	SubState      string `json:"sub_state"`
	UnitFileState string `json:"unit_file_state"`
}

type servicesResult struct {
	Services []serviceStatus `json:"services"`
}

func (d Deps) servicesStatus(ctx context.Context, raw json.RawMessage) (any, error) {
	var p servicesParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	wanted := map[string]bool{}
	for _, name := range p.Services {
		wanted[name] = true
	}
	all := len(wanted) == 0
	var selected []serviceStatus
	for _, s := range Services {
		if all || wanted[s.Name] {
			selected = append(selected, serviceStatus{Name: s.Name, Unit: s.Unit})
			delete(wanted, s.Name)
		}
	}
	if len(wanted) > 0 {
		return nil, apierr.New(apierr.InvalidParams, "unknown service")
	}

	args := []string{"show", "--property=Id,LoadState,ActiveState,SubState,UnitFileState", "--"}
	for _, s := range selected {
		args = append(args, s.Unit)
	}
	out, err := d.Sys.Exec.Run(ctx, "systemctl", args...)
	if err != nil {
		return nil, apierr.New(apierr.ExecFailed, "systemctl show failed")
	}
	byUnit := map[string]map[string]string{}
	for _, block := range strings.Split(strings.ReplaceAll(string(out.Stdout), "\r", ""), "\n\n") {
		props := map[string]string{}
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				props[k] = v
			}
		}
		if id := props["Id"]; id != "" {
			byUnit[id] = props
		}
	}
	for i := range selected {
		props, ok := byUnit[selected[i].Unit]
		if !ok {
			return nil, apierr.New(apierr.ExecFailed, "systemctl did not report %s", selected[i].Unit)
		}
		selected[i].LoadState = props["LoadState"]
		selected[i].ActiveState = props["ActiveState"]
		selected[i].SubState = props["SubState"]
		selected[i].UnitFileState = props["UnitFileState"]
		selected[i].Installed = props["LoadState"] != "not-found"
	}
	return servicesResult{Services: selected}, nil
}

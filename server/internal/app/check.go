// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/metrics"
	"github.com/81ondoz/ananas/server/internal/pve"
)

// Check exercises both channels to the host with the configuration of the service and prints one line per
// test. It only reads. It returns an error when a configured channel fails.
func Check(ctx context.Context, cfg *Config, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	failed := 0
	report := func(name string, err error, detail string) {
		if err != nil {
			failed++
			fmt.Fprintf(w, "FAIL  %-28s %v\n", name, err)
			return
		}
		fmt.Fprintf(w, "ok    %-28s %s\n", name, detail)
	}

	if cfg.Agent == nil {
		fmt.Fprintln(w, "skip  agent                        not configured")
	} else {
		ac, err := agentclient.New(agentclient.Config{
			URL: cfg.Agent.URL, CAFile: cfg.Agent.CAFile, CertFile: cfg.Agent.CertFile, KeyFile: cfg.Agent.KeyFile,
		})
		report("agent certificates", err, cfg.Agent.URL)
		if err == nil {
			v, err := ac.Version(ctx)
			detail := ""
			if v != nil {
				detail = fmt.Sprintf("agent %s, contract %s, %d operations", v.AgentVersion, v.ContractVersion, len(v.Operations))
			}
			report("agent version", err, detail)
			if err == nil {
				for _, op := range []string{"sys.info", "sys.services.status", "zfs.pool.status", "zfs.dataset.list",
					"smb.config.read", "nfs.exports.read"} {
					raw, err := ac.Call(ctx, "system", op, nil)
					report("agent "+op, err, fmt.Sprintf("%d bytes, matches the contract", len(raw)))
				}
				var ifaces []string
				err := ac.Stream(ctx, "system", "sys.metrics.stream", map[string]int{"interval_ms": 500, "count": 2},
					func(raw json.RawMessage) error {
						sample, err := metrics.FilterSample(raw)
						if err != nil {
							return err
						}
						ifaces = ifaces[:0]
						for _, n := range sample["network"].([]any) {
							ifaces = append(ifaces, fmt.Sprint(n.(map[string]any)["interface"]))
						}
						return nil
					})
				report("agent sys.metrics.stream", err, "interfaces kept: "+strings.Join(ifaces, " "))
			}
		}
	}

	if cfg.Proxmox == nil {
		fmt.Fprintln(w, "skip  proxmox                      not configured")
	} else {
		pc, err := pve.New(pve.Config{
			URL: cfg.Proxmox.URL, Node: cfg.Proxmox.Node, TokenID: cfg.Proxmox.TokenID,
			TokenFile: cfg.Proxmox.TokenFile, CAFile: cfg.Proxmox.CAFile, Fingerprint: cfg.Proxmox.Fingerprint,
		})
		report("proxmox configuration", err, cfg.Proxmox.URL)
		if err == nil {
			v, err := pc.Version(ctx)
			report("proxmox /version", err, "Proxmox VE "+v.Version)
			st, err := pc.NodeStatus(ctx)
			report("proxmox node status", err, fmt.Sprintf("%d CPUs, uptime %d s", st.CPUInfo.CPUs, st.Uptime))
			disks, err := pc.Disks(ctx)
			report("proxmox disks", err, fmt.Sprintf("%d disks", len(disks)))
			for _, d := range disks {
				sm, err := pc.SMART(ctx, d.DevPath)
				detail := ""
				if err == nil {
					detail = "health " + sm.Health
					if t, ok := sm.TemperatureC(); ok {
						detail += fmt.Sprintf(", %d °C", t)
					}
				}
				report("proxmox SMART "+d.DevPath, err, detail)
			}
			pools, err := pc.ZFSPools(ctx)
			report("proxmox ZFS pools", err, fmt.Sprintf("%d pools", len(pools)))
			stor, err := pc.Storages(ctx)
			if err == nil && len(stor) == 0 {
				err = errors.New("no storage visible: Datastore.Audit missing")
			}
			report("proxmox storages", err, fmt.Sprintf("%d storages", len(stor)))
			if cfg.Proxmox.VMID != 0 {
				detail := ""
				g, err := pc.LXCStatus(ctx, cfg.Proxmox.VMID)
				if err == nil {
					detail = g.Name + " " + g.Status
				}
				report("proxmox own container", err, detail)
			}
			perms, err := pc.Permissions(ctx)
			report("proxmox permissions", err, fmt.Sprintf("%d ACL paths", len(perms)))
			paths := make([]string, 0, len(perms))
			for p := range perms {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			for _, p := range paths {
				sort.Strings(perms[p])
				fmt.Fprintf(w, "      %-28s %s\n", p, strings.Join(perms[p], " "))
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d checks failed", failed)
	}
	return nil
}

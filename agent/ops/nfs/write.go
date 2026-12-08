// SPDX-License-Identifier: AGPL-3.0-only

package nfs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/zfs"
)

const (
	exportsPath = "/etc/exports.d/ananas.exports"
	header      = "# Managed by anaNAS. Do not edit: changes are overwritten.\n"
)

// ClientModel is one client of an export.
type ClientModel struct {
	Client string `json:"client"`
	Access string `json:"access"`
}

// ExportModel is one export as the backend describes it.
type ExportModel struct {
	Dataset string        `json:"dataset"`
	Squash  string        `json:"squash"`
	Group   string        `json:"group"`
	Clients []ClientModel `json:"clients"`
}

// client returns the canonical form of an address or a CIDR network. Host names and wildcards are refused.
func client(s string) (string, error) {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked().String(), nil
	}
	if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" {
		return a.String(), nil
	}
	return "", apierr.New(apierr.InvalidParams, "a client must be an address or a CIDR network")
}

// Render writes the exports file. paths maps each dataset to its mountpoint; gids maps the group of each
// export to its GID, the group all_squash maps everybody to. Every export carries "mp", so an
// unmounted dataset is not offered.
func Render(exports []ExportModel, paths map[string]string, gids map[string]int) (string, error) {
	var b strings.Builder
	b.WriteString(header)
	seenPath := map[string]bool{}
	for _, e := range exports {
		path := paths[e.Dataset]
		if path == "" {
			return "", apierr.New(apierr.NotFound, "dataset does not exist")
		}
		if seenPath[path] {
			return "", apierr.New(apierr.InvalidParams, "dataset %s is exported twice", e.Dataset)
		}
		seenPath[path] = true
		var squash string
		switch e.Squash {
		case "", "root":
			squash = "root_squash"
		case "none":
			squash = "no_root_squash"
		case "all":
			gid, ok := gids[e.Group]
			if !ok {
				gid = 65534 // nogroup: no access to a share root
			}
			squash = fmt.Sprintf("all_squash,anonuid=65534,anongid=%d", gid)
		default:
			return "", apierr.New(apierr.InvalidParams, "invalid squash mode")
		}
		if len(e.Clients) == 0 {
			return "", apierr.New(apierr.InvalidParams, "an export needs a client")
		}
		fmt.Fprintf(&b, "%q", path)
		seen := map[string]bool{}
		for _, c := range e.Clients {
			who, err := client(c.Client)
			if err != nil {
				return "", err
			}
			if seen[who] || (c.Access != "rw" && c.Access != "ro") {
				return "", apierr.New(apierr.InvalidParams, "client given twice or invalid access")
			}
			seen[who] = true
			fmt.Fprintf(&b, " %s(%s,sync,no_subtree_check,mp,%s)", who, c.Access, squash)
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

func (d Deps) exportsApply(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Exports []ExportModel `json:"exports"`
		Check   bool          `json:"check"` // compare only, write nothing (drift detection)
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	datasets := make([]string, 0, len(p.Exports))
	for _, e := range p.Exports {
		datasets = append(datasets, e.Dataset)
		for _, c := range e.Clients { // refuse a bad client before any command starts
			if _, err := client(c.Client); err != nil {
				return nil, err
			}
		}
	}
	paths, err := zfs.ShareRoots(ctx, d.Sys, d.Pools, datasets)
	if err != nil {
		return nil, err
	}
	gids := map[string]int{}
	for _, e := range p.Exports {
		if e.Group == "" {
			continue
		}
		if err := validate.Managed(d.Sys.Files, "etc/group", e.Group); err != nil {
			return nil, err
		}
		gids[e.Group], _ = validate.AccountID(d.Sys.Files, "etc/group", e.Group)
	}
	content, err := Render(p.Exports, paths, gids)
	if err != nil {
		return nil, err
	}
	previous, err := sysexec.ReadFile(d.Sys.Files, exportsPath, maxExportsFile)
	if p.Check {
		changed := []string{}
		if err != nil || string(previous) != content {
			changed = append(changed, exportsPath)
		}
		return map[string]any{"exports": len(p.Exports), "changed": changed}, nil
	}
	if err != nil {
		previous = []byte(header)
	}
	if err := d.Sys.Write.WriteFile(exportsPath, []byte(content), 0o644); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot write the exports file")
	}
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "exportfs", "-ra"); err != nil {
		// Put the previous table back: a broken file must not stay behind.
		_ = d.Sys.Write.WriteFile(exportsPath, previous, 0o644)
		_, _ = sysexec.Op(ctx, d.Sys.Exec, "exportfs", "-ra")
		return nil, err
	}
	return map[string]int{"exports": len(p.Exports)}, nil
}

// SPDX-License-Identifier: AGPL-3.0-only

// Package smb implements the "smb" family: reading and generating the Samba configuration, Samba accounts
// and sessions.
package smb

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// Deps are the dependencies of the family.
type Deps struct {
	Sys   sysexec.System
	Pools *validate.Pools
}

// Ops returns the operations of the family.
func Ops(d Deps) []registry.Op {
	return []registry.Op{
		{Name: "smb.config.read", Handler: d.configRead},
		{Name: "smb.config.apply", Handler: d.configApply},
		{Name: "smb.share.prepare", Handler: d.sharePrepare},
		{Name: "smb.user.setpassword", Handler: d.userSetPassword, Sensitive: true},
		{Name: "smb.user.setenabled", Handler: d.userSetEnabled},
		{Name: "smb.sessions.list", Handler: d.sessionsList},
		{Name: "smb.session.kill", Handler: d.sessionKill},
	}
}

// Share is one section of the Samba configuration other than [global].
type Share struct {
	Name       string            `json:"name"`
	Parameters map[string]string `json:"parameters"`
}

// Config is the result of smb.config.read.
type Config struct {
	Installed bool              `json:"installed"`
	Global    map[string]string `json:"global"`
	Shares    []Share           `json:"shares"`
}

func (d Deps) configRead(ctx context.Context, _ json.RawMessage) (any, error) {
	// testparm -s prints the configuration it loaded, with includes resolved, and never prompts.
	out, err := d.Sys.Exec.Run(ctx, "testparm", "-s")
	if errors.Is(err, sysexec.ErrNotInstalled) {
		return Config{Installed: false, Global: map[string]string{}, Shares: []Share{}}, nil
	}
	if err != nil {
		var ee *sysexec.ExitError
		if errors.As(err, &ee) {
			return nil, apierr.New(apierr.ExecFailed, "testparm failed: %s", sysexec.FirstLine(ee.Stderr))
		}
		return nil, apierr.New(apierr.ExecFailed, "testparm could not be run")
	}
	cfg := Parse(string(out.Stdout))
	cfg.Installed = true
	return cfg, nil
}

// Parse reads the INI-style output of testparm.
func Parse(s string) Config {
	cfg := Config{Global: map[string]string{}, Shares: []Share{}}
	var current map[string]string
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && line[len(line)-1] == ']' {
			name := line[1 : len(line)-1]
			if strings.EqualFold(name, "global") {
				current = cfg.Global
			} else {
				current = map[string]string{}
				cfg.Shares = append(cfg.Shares, Share{Name: name, Parameters: current})
			}
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || current == nil {
			continue
		}
		current[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return cfg
}

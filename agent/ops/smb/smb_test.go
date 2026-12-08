// SPDX-License-Identifier: AGPL-3.0-only

package smb

import (
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// Output of "testparm -s" on Debian 13 with the stock smb.conf plus one data share.
const testparmOutput = `# Global parameters
[global]
	log file = /var/log/samba/log.%m
	map to guest = Bad User
	passwd chat = *Enter\snew\s*\spassword:* %n\n *Retype\snew\s*\spassword:* %n\n *password\supdated\ssuccessfully* .
	server role = standalone server
	idmap config * : backend = tdb


[homes]
	browseable = No
	comment = Home Directories
	valid users = %S


[Media Files]
	path = /tank/media
	read only = No
	veto files = /.DS_Store/a=b/
`

func harness(t *testing.T) (*optest.Harness, *sysexec.Fake) {
	fake := sysexec.NewFake()
	return optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake, Files: fstest.MapFS{}}})), fake
}

func TestConfigRead(t *testing.T) {
	h, fake := harness(t)
	fake.OnResult(sysexec.Result{
		Stdout: []byte(testparmOutput),
		Stderr: []byte("Load smb config files from /etc/samba/smb.conf\nLoaded services file OK.\n"),
	}, nil, "testparm", "-s")

	var cfg Config
	h.Call("smb.config.read", `{}`, &cfg)
	if !cfg.Installed {
		t.Error("installed = false")
	}
	if cfg.Global["server role"] != "standalone server" || cfg.Global["idmap config * : backend"] != "tdb" ||
		cfg.Global["map to guest"] != "Bad User" {
		t.Errorf("unexpected global: %v", cfg.Global)
	}
	if len(cfg.Shares) != 2 || cfg.Shares[0].Name != "homes" || cfg.Shares[1].Name != "Media Files" {
		t.Fatalf("unexpected shares: %+v", cfg.Shares)
	}
	media := cfg.Shares[1].Parameters
	if media["path"] != "/tank/media" || media["read only"] != "No" || media["veto files"] != "/.DS_Store/a=b/" {
		t.Errorf("unexpected share parameters: %v (a value may contain '=')", media)
	}
	if calls := fake.Calls(); len(calls) != 1 || calls[0].String() != "testparm -s" {
		t.Errorf("unexpected commands: %v", calls)
	}
}

func TestConfigReadSambaNotInstalled(t *testing.T) {
	h, fake := harness(t)
	fake.OnMissing("testparm")
	var cfg Config
	h.Call("smb.config.read", `{}`, &cfg)
	if cfg.Installed || len(cfg.Global) != 0 || len(cfg.Shares) != 0 {
		t.Errorf("unexpected result: %+v", cfg)
	}
}

func TestConfigReadBrokenConfiguration(t *testing.T) {
	h, fake := harness(t)
	fake.OnExit(1, "Error loading services.\n", "testparm", "-s")
	h.Fail("smb.config.read", `{}`, apierr.ExecFailed)
}

// The operation takes no parameters: nothing a caller sends can reach the command line.
func TestConfigReadRejectsParameters(t *testing.T) {
	for _, params := range []string{`{"file":"/etc/shadow"}`, `{"args":["-s","/etc/shadow"]}`, `{"section":"x;id"}`} {
		h, fake := harness(t)
		h.Fail("smb.config.read", params, apierr.InvalidParams)
		if len(fake.Calls()) != 0 {
			t.Errorf("%s: commands started: %v", params, fake.Calls())
		}
	}
}

func TestParseIgnoresLinesOutsideSections(t *testing.T) {
	cfg := Parse("stray = 1\n; comment\n[GLOBAL]\nworkgroup = HOME\nno equals sign\n[empty]\n")
	if len(cfg.Global) != 1 || cfg.Global["workgroup"] != "HOME" || len(cfg.Shares) != 1 || len(cfg.Shares[0].Parameters) != 0 {
		t.Errorf("unexpected parse: %+v", cfg)
	}
}

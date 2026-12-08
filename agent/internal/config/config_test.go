// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const valid = `
listen: "10.255.255.1:8443"
tls:
  ca_file: /etc/ananas/tls/ca.crt
  cert_file: /etc/ananas/tls/agent.crt
  key_file: /etc/ananas/tls/agent.key
  allowed_clients: [ananas-api]
nas_pools:
  - testpool
  - datapool
audit_log: /var/log/ananas/audit.log
`

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "10.255.255.1:8443" || len(cfg.NASPools) != 2 || cfg.NASPools[1] != "datapool" ||
		cfg.TLS.AllowedClients[0] != "ananas-api" {
		t.Errorf("unexpected config: %+v", cfg)
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := Parse([]byte("listen: '[fd00::1]:8443'\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLS.CAFile != "/etc/ananas/tls/ca.crt" || cfg.TLS.KeyFile != "/etc/ananas/tls/agent.key" ||
		cfg.AuditLog != "/var/log/ananas/audit.log" || len(cfg.TLS.AllowedClients) != 1 || len(cfg.NASPools) != 0 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestInvalid(t *testing.T) {
	cases := map[string]string{
		"no listen":             "nas_pools: [testpool]\n",
		"every interface":       "listen: '0.0.0.0:8443'\n",
		"every interface, IPv6": "listen: '[::]:8443'\n",
		"empty host":            "listen: ':8443'\n",
		"host name":             "listen: 'pve-host.local:8443'\n",
		"no port":               "listen: '10.0.0.1'\n",
		"port zero":             "listen: '10.0.0.1:0'\n",
		"port too large":        "listen: '10.0.0.1:70000'\n",
		"unknown key":           "listen: '10.0.0.1:8443'\nshell: /bin/sh\n",
		"unknown tls key":       "listen: '10.0.0.1:8443'\ntls: {insecure: true}\n",
		"relative path":         "listen: '10.0.0.1:8443'\naudit_log: audit.log\n",
		"relative key":          "listen: '10.0.0.1:8443'\ntls: {key_file: ../agent.key}\n",
		"bad pool":              "listen: '10.0.0.1:8443'\nnas_pools: ['tank; rm -rf /']\n",
		"bad device":            "listen: '10.0.0.1:8443'\nbind_device: 'vmbr1; id'\n",
		"long device":           "listen: '10.0.0.1:8443'\nbind_device: 'abcdefghijklmnop'\n",
		"dataset as pool":       "listen: '10.0.0.1:8443'\nnas_pools: [tank/data]\n",
		"empty pool":            "listen: '10.0.0.1:8443'\nnas_pools: ['']\n",
		"duplicate pool":        "listen: '10.0.0.1:8443'\nnas_pools: [tank, tank]\n",
		"wildcard client":       "listen: '10.0.0.1:8443'\ntls: {allowed_clients: ['*']}\n",
		"not YAML":              "listen: [unclosed\n",
		"wrong type":            "listen: '10.0.0.1:8443'\nnas_pools: tank\n",
	}
	for name, doc := range cases {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if _, err := Load(path); err == nil {
		t.Error("missing file accepted")
	}
	if err := os.WriteFile(path, []byte("listen: nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "agent.yaml") {
		t.Errorf("error should name the file: %v", err)
	}
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Error(err)
	}
}

// The example shipped in the package must always be a valid configuration.
func TestShippedExampleIsValid(t *testing.T) {
	data, err := os.ReadFile("../../../deploy/agent/agent.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(data); err != nil {
		t.Errorf("deploy/agent/agent.example.yaml: %v", err)
	}
}

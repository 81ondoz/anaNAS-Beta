// SPDX-License-Identifier: AGPL-3.0-only

// Package config loads and validates /etc/ananas/agent.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/81ondoz/ananas/agent/internal/validate"
)

// DefaultPath is where the agent looks for its configuration.
const DefaultPath = "/etc/ananas/agent.yaml"

// TLS holds the mutual TLS material of the agent.
type TLS struct {
	CAFile         string   `yaml:"ca_file"`
	CertFile       string   `yaml:"cert_file"`
	KeyFile        string   `yaml:"key_file"`
	AllowedClients []string `yaml:"allowed_clients"`
}

// Config is the content of agent.yaml.
type Config struct {
	// Listen is "IP:port". It must be a specific address: the agent never listens on every interface.
	Listen string `yaml:"listen"`
	// BindDevice, when set, binds the listener to that network device (SO_BINDTODEVICE,): the address of
	// the internal bridge then does not answer through another interface, even to a LAN host with a route.
	BindDevice string `yaml:"bind_device"`
	TLS        TLS    `yaml:"tls"`
	// NASPools are the only ZFS pools the agent works on.
	NASPools []string `yaml:"nas_pools"`
	// NASRoots are datasets the agent works in as well, for a pool it does not own: rpool/nas on a host
	// with Proxmox installed on ZFS. A pool root here is the same as an entry of nas_pools.
	NASRoots []string `yaml:"nas_roots"`
	// AuditLog is the append-only audit file.
	AuditLog string `yaml:"audit_log"`
	// DevAllowLocalWebDAV is a development switch: a WebDAV cloud account may then name this host itself (a
	// stand-in served on 127.0.0.1 by the acceptance scripts). Never set on a NAS in use.
	DevAllowLocalWebDAV bool `yaml:"dev_allow_local_webdav"`
}

var deviceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

var clientNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Load reads, defaults and validates the configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes a configuration document. Unknown keys are errors.
func Parse(data []byte) (*Config, error) {
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.TLS.CAFile == "" {
		c.TLS.CAFile = "/etc/ananas/tls/ca.crt"
	}
	if c.TLS.CertFile == "" {
		c.TLS.CertFile = "/etc/ananas/tls/agent.crt"
	}
	if c.TLS.KeyFile == "" {
		c.TLS.KeyFile = "/etc/ananas/tls/agent.key"
	}
	if len(c.TLS.AllowedClients) == 0 {
		c.TLS.AllowedClients = []string{"ananas-api"}
	}
	if c.AuditLog == "" {
		c.AuditLog = "/var/log/ananas/audit.log"
	}
}

// Validate checks every field.
func (c *Config) Validate() error {
	var errs []error
	if err := checkListen(c.Listen); err != nil {
		errs = append(errs, fmt.Errorf("listen: %w", err))
	}
	if c.BindDevice != "" && !deviceRe.MatchString(c.BindDevice) {
		errs = append(errs, errors.New("bind_device: invalid device name"))
	}
	for name, p := range map[string]string{
		"tls.ca_file": c.TLS.CAFile, "tls.cert_file": c.TLS.CertFile, "tls.key_file": c.TLS.KeyFile,
		"audit_log": c.AuditLog,
	} {
		if !isAbs(p) {
			errs = append(errs, fmt.Errorf("%s: must be an absolute path", name))
		}
	}
	for _, cn := range c.TLS.AllowedClients {
		if !clientNameRe.MatchString(cn) {
			errs = append(errs, fmt.Errorf("tls.allowed_clients: invalid name %q", cn))
		}
	}
	seen := map[string]bool{}
	for _, pool := range c.NASPools {
		if err := validate.PoolName(pool); err != nil {
			errs = append(errs, fmt.Errorf("nas_pools: invalid pool name %q", pool))
		}
		if seen[pool] {
			errs = append(errs, fmt.Errorf("nas_pools: %q listed twice", pool))
		}
		seen[pool] = true
	}
	for _, root := range c.NASRoots {
		if _, err := validate.DatasetName(root); err != nil {
			errs = append(errs, fmt.Errorf("nas_roots: invalid dataset name %q", root))
		} else if validate.GuestVolume(root) {
			errs = append(errs, fmt.Errorf("nas_roots: %q is a Proxmox guest volume", root))
		}
		if seen[root] {
			errs = append(errs, fmt.Errorf("nas_roots: %q listed twice", root))
		}
		seen[root] = true
	}
	return errors.Join(errs...)
}

// Roots returns nas_pools and nas_roots together: every root the agent may work in.
func (c *Config) Roots() []string {
	return append(append([]string{}, c.NASPools...), c.NASRoots...)
}

func checkListen(listen string) error {
	if listen == "" {
		return errors.New("required")
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return errors.New("host must be an IP address")
	}
	if addr.IsUnspecified() {
		return errors.New("must be a specific address, not every interface")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("invalid port")
	}
	return nil
}

// isAbs accepts host (Linux) absolute paths and, for tests on other systems, native absolute paths.
func isAbs(p string) bool {
	return strings.HasPrefix(p, "/") || filepath.IsAbs(p)
}

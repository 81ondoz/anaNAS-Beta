// SPDX-License-Identifier: AGPL-3.0-only

// Package pve is a small client for the Proxmox VE API, limited to what anaNAS needs. It authenticates with
// an API token of the dedicated user ananas@pve, which holds only the privileges of the anaNAS role (see
// deploy/setup-pve.sh), never with root@pam.
//
// The server certificate is always verified: against a CA file (normally /etc/pve/pve-root-ca.pem of the
// host), or against a pinned SHA-256 fingerprint of the certificate.
package pve

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxReply = 8 << 20

var (
	// ErrUnavailable reports that the API could not be reached.
	ErrUnavailable = errors.New("Proxmox API unavailable")

	tokenIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+![A-Za-z0-9._-]+$`)
	secretRe  = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)
	nodeRe    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	diskRe    = regexp.MustCompile(`^/dev/[A-Za-z0-9][A-Za-z0-9_.:+-]*(/[A-Za-z0-9][A-Za-z0-9_.:+-]*)*$`)
	nameRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,254}$`)
)

// Error is an error reply of the API.
type Error struct {
	Status  int    // HTTP status
	Message string // reason given by Proxmox, for example "Permission check failed (/nodes/pve-host, Sys.Audit)"
}

func (e *Error) Error() string { return fmt.Sprintf("Proxmox API: HTTP %d: %s", e.Status, e.Message) }

// IsForbidden reports whether err is a permission failure: the token lacks a privilege.
func IsForbidden(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusForbidden
}

// Config locates the API and the credentials.
type Config struct {
	URL         string // for example "https://192.168.10.200:8006"
	Node        string // node name, for example "pve-host"
	TokenID     string // "ananas@pve!api"
	TokenFile   string // file holding the token secret, mode 0600
	CAFile      string // CA that signed the API certificate; or
	Fingerprint string // SHA-256 fingerprint of the API certificate (colons optional)
}

// Client is safe for concurrent use.
type Client struct {
	base string
	node string
	auth string
	http *http.Client
}

// New reads the token secret and the CA from disk and returns a client.
func New(cfg Config) (*Client, error) {
	secret, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("Proxmox token file: %w", err)
	}
	var caPEM []byte
	if cfg.CAFile != "" {
		if caPEM, err = os.ReadFile(cfg.CAFile); err != nil {
			return nil, fmt.Errorf("Proxmox CA file: %w", err)
		}
	}
	return NewFromSecret(cfg, strings.TrimSpace(string(secret)), caPEM)
}

// NewFromSecret returns a client from a secret and a CA held in memory (cfg.TokenFile and cfg.CAFile are
// ignored).
func NewFromSecret(cfg Config, secret string, caPEM []byte) (*Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("Proxmox URL must be https://host:port, got %q", cfg.URL)
	}
	if !nodeRe.MatchString(cfg.Node) {
		return nil, fmt.Errorf("invalid Proxmox node name %q", cfg.Node)
	}
	if !tokenIDRe.MatchString(cfg.TokenID) {
		return nil, fmt.Errorf("Proxmox token ID must look like user@realm!name")
	}
	if strings.HasPrefix(cfg.TokenID, "root@") {
		return nil, errors.New("refusing to use a root token: create the ananas@pve user with deploy/setup-pve.sh")
	}
	if !secretRe.MatchString(secret) {
		return nil, errors.New("Proxmox token secret is empty or malformed")
	}
	tlsConf := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case len(caPEM) > 0:
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("Proxmox CA file: no certificate found")
		}
		tlsConf.RootCAs = pool
	case cfg.Fingerprint != "":
		want, err := hex.DecodeString(strings.ReplaceAll(cfg.Fingerprint, ":", ""))
		if err != nil || len(want) != sha256.Size {
			return nil, errors.New("Proxmox fingerprint must be a SHA-256 in hexadecimal")
		}
		// Pinning replaces chain verification: the certificate presented must be exactly the pinned one.
		tlsConf.InsecureSkipVerify = true //nolint:gosec // verified by VerifyConnection below
		tlsConf.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no server certificate")
			}
			got := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if !strings.EqualFold(hex.EncodeToString(got[:]), hex.EncodeToString(want)) {
				return errors.New("server certificate does not match the pinned fingerprint")
			}
			return nil
		}
	default:
		return nil, errors.New("Proxmox: set ca_file or fingerprint; the certificate is never left unverified")
	}
	tr := &http.Transport{
		TLSClientConfig:       tlsConf,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
	}
	return &Client{
		base: "https://" + u.Host + "/api2/json",
		node: cfg.Node,
		auth: "PVEAPIToken=" + cfg.TokenID + "=" + secret,
		http: &http.Client{Transport: tr, Timeout: 60 * time.Second},
	}, nil
}

// Node returns the node this client works on.
func (c *Client) Node() string { return c.node }

func (c *Client) get(ctx context.Context, path string, query url.Values, out any) error {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.auth)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		// Never wrap the *url.Error as is: keep the message free of anything but the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if len(body) > maxReply {
		return fmt.Errorf("Proxmox API: reply larger than %d bytes", maxReply)
	}
	if resp.StatusCode != http.StatusOK {
		return &Error{Status: resp.StatusCode, Message: errorMessage(resp, body)}
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("Proxmox API: reply is not JSON: %w", err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("Proxmox API: unexpected reply for %s: %w", path, err)
	}
	return nil
}

// errorMessage extracts the reason of a failure: Proxmox puts it in the HTTP reason phrase and sometimes in
// a "message" or "errors" member of the body.
func errorMessage(resp *http.Response, body []byte) string {
	var b struct {
		Message string            `json:"message"`
		Errors  map[string]string `json:"errors"`
	}
	if json.Unmarshal(body, &b) == nil {
		if msg := strings.TrimSpace(b.Message); msg != "" {
			return msg
		}
		for k, v := range b.Errors {
			return k + ": " + strings.TrimSpace(v)
		}
	}
	reason := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
	if reason == "" {
		reason = http.StatusText(resp.StatusCode)
	}
	return reason
}

// Flex is an integer that Proxmox sometimes sends as a string or as "N/A"; Valid is false in that case.
type Flex struct {
	Value int64
	Valid bool
}

// UnmarshalJSON implements json.Unmarshaler.
func (f *Flex) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		*f = Flex{}
		return nil
	}
	*f = Flex{Value: int64(n), Valid: true}
	return nil
}

// MarshalJSON implements json.Marshaler: a number, or null.
func (f Flex) MarshalJSON() ([]byte, error) {
	if !f.Valid {
		return []byte("null"), nil
	}
	return strconv.AppendInt(nil, f.Value, 10), nil
}

// Version is the result of GET /version.
type Version struct {
	Version string `json:"version"`
	Release string `json:"release"`
	RepoID  string `json:"repoid"`
}

// Version needs no privilege: any valid token can read it. It doubles as a credentials check.
func (c *Client) Version(ctx context.Context) (*Version, error) {
	var v Version
	return &v, c.get(ctx, "/version", nil, &v)
}

// NodeStatus is a subset of GET /nodes/{node}/status.
type NodeStatus struct {
	Uptime     int64    `json:"uptime"`
	CPU        float64  `json:"cpu"`
	Wait       float64  `json:"wait"`
	LoadAvg    []string `json:"loadavg"`
	PVEVersion string   `json:"pveversion"`
	KVersion   string   `json:"kversion"`
	CPUInfo    struct {
		Model   string `json:"model"`
		CPUs    int    `json:"cpus"`
		Cores   int    `json:"cores"`
		Sockets int    `json:"sockets"`
	} `json:"cpuinfo"`
	Memory struct {
		Total     int64 `json:"total"`
		Used      int64 `json:"used"`
		Free      int64 `json:"free"`
		Available int64 `json:"available"`
	} `json:"memory"`
	Swap struct {
		Total int64 `json:"total"`
		Used  int64 `json:"used"`
		Free  int64 `json:"free"`
	} `json:"swap"`
	RootFS struct {
		Total int64 `json:"total"`
		Used  int64 `json:"used"`
		Avail int64 `json:"avail"`
	} `json:"rootfs"`
}

// NodeStatus needs Sys.Audit on /nodes/{node}.
func (c *Client) NodeStatus(ctx context.Context) (*NodeStatus, error) {
	var s NodeStatus
	return &s, c.get(ctx, "/nodes/"+c.node+"/status", nil, &s)
}

// Disk is one entry of GET /nodes/{node}/disks/list.
type Disk struct {
	DevPath  string `json:"devpath"`
	ByIDLink string `json:"by_id_link"`
	Model    string `json:"model"`
	Vendor   string `json:"vendor"`
	Serial   string `json:"serial"`
	WWN      string `json:"wwn"`
	Size     int64  `json:"size"`
	Type     string `json:"type"`    // hdd, ssd, nvme, usb, unknown
	Health   string `json:"health"`  // PASSED, FAILED, UNKNOWN, OK
	Wearout  Flex   `json:"wearout"` // percentage of life left; not valid when the disk does not report it
	RPM      Flex   `json:"rpm"`
	Used     string `json:"used"` // what the disk is used for: "ZFS", "LVM", "BIOS boot", "partitions", ...
	GPT      Flex   `json:"gpt"`
}

// Disks needs Sys.Audit. It was verified with the privilege on /; whether the node path alone is enough was not
// tested on a real host.
func (c *Client) Disks(ctx context.Context) ([]Disk, error) {
	var d []Disk
	return d, c.get(ctx, "/nodes/"+c.node+"/disks/list", nil, &d)
}

// SMART is the result of GET /nodes/{node}/disks/smart.
type SMART struct {
	Health     string `json:"health"`
	Type       string `json:"type"` // "ata" (attributes) or "text" (NVMe, SAS)
	Text       string `json:"text,omitempty"`
	Wearout    Flex   `json:"wearout"`
	Attributes []struct {
		ID        Flex   `json:"id"`
		Name      string `json:"name"`
		Value     Flex   `json:"value"`
		Worst     Flex   `json:"worst"`
		Threshold Flex   `json:"threshold"`
		Raw       string `json:"raw"`
		Fail      string `json:"fail"`
	} `json:"attributes,omitempty"`
}

var nvmeTempRe = regexp.MustCompile(`(?m)^Temperature:\s+(\d+)\s+Celsius`)

// TemperatureC extracts the temperature in degrees Celsius: from the NVMe health text, or from ATA
// attribute 194 (or 190). ok is false when the disk does not report one.
func (s *SMART) TemperatureC() (temp int, ok bool) {
	if m := nvmeTempRe.FindStringSubmatch(s.Text); m != nil {
		n, err := strconv.Atoi(m[1])
		return n, err == nil
	}
	for _, want := range []int64{194, 190} {
		for _, a := range s.Attributes {
			if a.ID.Valid && a.ID.Value == want {
				fields := strings.Fields(a.Raw) // "34 (Min/Max 20/45)"
				if len(fields) > 0 {
					if n, err := strconv.Atoi(fields[0]); err == nil && n > 0 && n < 150 {
						return n, true
					}
				}
			}
		}
	}
	return 0, false
}

// ValidDisk reports whether s is a device path the client is willing to send to the API.
func ValidDisk(s string) bool {
	return len(s) <= 255 && diskRe.MatchString(s) && !strings.Contains(s, "..")
}

// SMART needs Sys.Audit on / (the node path is not enough). disk is a device path such as "/dev/nvme0n1".
func (c *Client) SMART(ctx context.Context, disk string) (*SMART, error) {
	if !ValidDisk(disk) {
		return nil, fmt.Errorf("invalid disk path")
	}
	var s SMART
	return &s, c.get(ctx, "/nodes/"+c.node+"/disks/smart", url.Values{"disk": {disk}}, &s)
}

// ZFSPool is one entry of GET /nodes/{node}/disks/zfs.
type ZFSPool struct {
	Name   string  `json:"name"`
	Health string  `json:"health"`
	Size   int64   `json:"size"`
	Alloc  int64   `json:"alloc"`
	Free   int64   `json:"free"`
	Frag   int     `json:"frag"`
	Dedup  float64 `json:"dedup"`
}

// ZFSPools needs Sys.Audit on / (the node path is not enough). It lists every pool of the host, not only the NAS pools.
func (c *Client) ZFSPools(ctx context.Context) ([]ZFSPool, error) {
	var p []ZFSPool
	return p, c.get(ctx, "/nodes/"+c.node+"/disks/zfs", nil, &p)
}

// Storage is one entry of GET /nodes/{node}/storage.
type Storage struct {
	Storage string `json:"storage"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Active  int    `json:"active"`
	Enabled int    `json:"enabled"`
	Shared  int    `json:"shared"`
	Total   int64  `json:"total"`
	Used    int64  `json:"used"`
	Avail   int64  `json:"avail"`
}

// Storages needs no privilege to be called, but lists only the storages on which the token has
// Datastore.Audit (on /storage/{id} or a parent path): the others are left out silently.
func (c *Client) Storages(ctx context.Context) ([]Storage, error) {
	var s []Storage
	return s, c.get(ctx, "/nodes/"+c.node+"/storage", nil, &s)
}

// GuestStatus is a subset of GET /nodes/{node}/lxc/{vmid}/status/current.
type GuestStatus struct {
	VMID   Flex   `json:"vmid"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Uptime int64  `json:"uptime"`
	Mem    int64  `json:"mem"`
	MaxMem int64  `json:"maxmem"`
	Disk   int64  `json:"disk"`
	MaxDsk int64  `json:"maxdisk"`
}

// LXCStatus needs VM.Audit on /vms/{vmid}. anaNAS uses it only on its own container.
func (c *Client) LXCStatus(ctx context.Context, vmid int) (*GuestStatus, error) {
	if vmid < 100 || vmid > 999999999 {
		return nil, fmt.Errorf("invalid guest ID %d", vmid)
	}
	var s GuestStatus
	return &s, c.get(ctx, fmt.Sprintf("/nodes/%s/lxc/%d/status/current", c.node, vmid), nil, &s)
}

// Permissions returns the privileges of the calling token, by ACL path (GET /access/permissions). It needs
// no privilege, and lets the backend report a token that is missing one, or that has too many.
func (c *Client) Permissions(ctx context.Context) (map[string][]string, error) {
	var raw map[string]map[string]Flex
	if err := c.get(ctx, "/access/permissions", nil, &raw); err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(raw))
	for path, privs := range raw {
		for priv, on := range privs {
			if on.Valid && on.Value != 0 {
				out[path] = append(out[path], priv)
			}
		}
	}
	return out, nil
}

// ValidName reports whether s is acceptable as a pool or storage name in an API path.
func ValidName(s string) bool { return nameRe.MatchString(s) }

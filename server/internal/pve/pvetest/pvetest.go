// SPDX-License-Identifier: AGPL-3.0-only

// Package pvetest runs a simulated Proxmox VE API for tests. It checks the API token and reproduces the
// permission checks of the real endpoints (as verified on Proxmox VE 9.2), so a test
// can prove that the backend works with the anaNAS role and nothing more.
package pvetest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	// Node is the name of the simulated node.
	Node = "pvetest"
	// TokenID and Secret are the credentials the simulated API accepts.
	TokenID = "ananas@pve!api"
	Secret  = "11111111-2222-3333-4444-555555555555"
	// VMID is the container the default token may look at.
	VMID = 120
)

// Server is a running simulated API.
type Server struct {
	URL         string
	CAPEM       []byte // certificate to trust (the server certificate itself)
	Fingerprint string // SHA-256 of the server certificate

	mu       sync.Mutex
	privs    map[string][]string // ACL path -> privileges, inherited by sub-paths
	requests []string
}

// Start runs a simulated API whose token holds the privileges of the anaNAS role.
func Start(t *testing.T) *Server {
	t.Helper()
	s := &Server{}
	s.SetPrivileges(map[string][]string{
		"/":                          {"Sys.Audit", "Datastore.Audit"},
		fmt.Sprintf("/vms/%d", VMID): {"VM.Audit"},
	})
	ts := httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(ts.Close)
	s.URL = ts.URL
	cert := ts.Certificate()
	s.CAPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	sum := sha256.Sum256(cert.Raw)
	s.Fingerprint = hex.EncodeToString(sum[:])
	return s
}

// SetPrivileges replaces the privileges of the token.
func (s *Server) SetPrivileges(p map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.privs = p
}

// Requests returns "METHOD path?query" of every authenticated request received.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// has reports whether the token holds priv on path, directly or inherited from a parent path.
func (s *Server) has(path, priv string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p := path; ; {
		for _, have := range s.privs[p] {
			if have == priv {
				return true
			}
		}
		i := strings.LastIndexByte(p, '/')
		if i <= 0 {
			if p == "/" {
				return false
			}
			p = "/"
			continue
		}
		p = p[:i]
	}
}

func reply(w http.ResponseWriter, data string) {
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	fmt.Fprintf(w, `{"data":%s}`, data)
}

func deny(w http.ResponseWriter, path, priv string) {
	// Proxmox reports the reason in the HTTP reason phrase; net/http cannot set one, so the simulated API
	// uses the "message" member, which the real API also fills in for some errors.
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	w.WriteHeader(http.StatusForbidden)
	fmt.Fprintf(w, `{"data":null,"message":"Permission check failed (%s, %s)"}`, path, priv)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "PVEAPIToken="+TokenID+"="+Secret {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"data":null,"message":"invalid token value!"}`)
		return
	}
	s.mu.Lock()
	entry := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		entry += "?" + r.URL.RawQuery
	}
	s.requests = append(s.requests, entry)
	s.mu.Unlock()

	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	node := "/nodes/" + Node
	need := func(aclPath, priv string) bool {
		if s.has(aclPath, priv) {
			return true
		}
		deny(w, aclPath, priv)
		return false
	}
	switch path {
	case "/version":
		reply(w, `{"release":"9.2","repoid":"0123456789abcdef","version":"9.2.10"}`)
	case "/access/permissions":
		s.mu.Lock()
		out := map[string]map[string]int{}
		for p, privs := range s.privs {
			out[p] = map[string]int{}
			for _, priv := range privs {
				out[p][priv] = 1
			}
		}
		s.mu.Unlock()
		data, _ := json.Marshal(out)
		reply(w, string(data))
	case node + "/status":
		if need(node, "Sys.Audit") {
			reply(w, nodeStatus)
		}
	case node + "/disks/list":
		// The real failure names no privilege. That Sys.Audit on the node alone is enough is an assumption.
		if s.has(node, "Sys.Audit") {
			reply(w, disks)
		} else {
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"data":null,"message":"Permission check failed"}`)
		}
	case node + "/disks/zfs": // checked on "/", not on the node
		if need("/", "Sys.Audit") {
			reply(w, `[{"alloc":1048576,"dedup":1,"frag":2,"free":8052015104,"health":"ONLINE","name":"testpool","size":8053063680}]`)
		}
	case node + "/disks/smart": // checked on "/", not on the node
		if !need("/", "Sys.Audit") {
			return
		}
		switch r.URL.Query().Get("disk") {
		case "/dev/nvme0n1":
			reply(w, smartNVMe)
		case "/dev/sda":
			reply(w, smartATA)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"data":null,"message":"no such disk"}`)
		}
	case node + "/storage":
		// Like the real API: no error, storages the token cannot audit are just left out.
		if s.has("/storage/local", "Datastore.Audit") {
			reply(w, `[{"active":1,"avail":25973309440,"content":"iso,backup,vztmpl","enabled":1,"shared":0,"storage":"local","total":100861726720,"type":"dir","used":69717680128}]`)
		} else {
			reply(w, `[]`)
		}
	case fmt.Sprintf("%s/lxc/%d/status/current", node, VMID):
		if need(fmt.Sprintf("/vms/%d", VMID), "VM.Audit") {
			reply(w, fmt.Sprintf(`{"vmid":%d,"name":"ananas-ui","status":"running","uptime":120,"mem":52428800,"maxmem":1073741824,"disk":0,"maxdisk":8589934592}`, VMID))
		}
	default:
		if strings.HasPrefix(path, node+"/lxc/") {
			parts := strings.Split(path, "/")
			deny(w, "/vms/"+parts[4], "VM.Audit")
			return
		}
		w.WriteHeader(http.StatusNotImplemented)
		fmt.Fprint(w, `{"data":null,"message":"Method 'GET `+"x"+`' not implemented"}`)
	}
}

const nodeStatus = `{"cpu":0.0171,"wait":0.001,"uptime":348168,"loadavg":["0.11","0.32","0.39"],
 "pveversion":"pve-manager/9.2.10/0123456789abcdef","kversion":"Linux 7.0.14-11-pve #1 SMP",
 "cpuinfo":{"cores":4,"cpus":8,"model":"Test CPU","sockets":1,"mhz":"800.254","user_hz":100},
 "memory":{"available":11622944768,"free":12074946560,"total":33322790912,"used":21699846144},
 "swap":{"free":8589901824,"total":8589930496,"used":28672},
 "rootfs":{"avail":25972363264,"free":31143100416,"total":100861726720,"used":69718626304}}`

const disks = `[
 {"by_id_link":"/dev/disk/by-id/nvme-TEST_NVME_SN0001","devpath":"/dev/nvme0n1","gpt":1,"health":"PASSED",
  "model":"TEST NVME 512GB","osdid":-1,"osdid-list":null,"rpm":0,"serial":"SN0001","size":512110190592,
  "type":"nvme","used":"BIOS boot","vendor":"unknown","wearout":92,"wwn":"eui.0000000000000001"},
 {"by_id_link":"/dev/disk/by-id/ata-TEST_HDD_SN0002","devpath":"/dev/sda","gpt":1,"health":"PASSED",
  "model":"TEST HDD 4TB","osdid":-1,"osdid-list":null,"rpm":"5400","serial":"SN0002","size":4000787030016,
  "type":"hdd","used":"ZFS","vendor":"ATA     ","wearout":"N/A","wwn":"0x5000000000000002"}]`

const smartNVMe = `{"health":"PASSED","type":"text","wearout":100,"text":"\nSMART/Health Information (NVMe Log 0x02, NSID 0xffffffff)\nCritical Warning:                   0x00\nTemperature:                        31 Celsius\nAvailable Spare:                    100%\nPercentage Used:                    0%\nPower On Hours:                     15,966\nUnsafe Shutdowns:                   239\n\n"}`

const smartATA = `{"health":"PASSED","type":"ata","attributes":[
 {"id":"  5","name":"Reallocated_Sector_Ct","value":100,"worst":100,"threshold":10,"raw":"0","fail":"-","flags":"PO--CK","normalized":100},
 {"id":"194","name":"Temperature_Celsius","value":66,"worst":50,"threshold":0,"raw":"34 (Min/Max 20/45)","fail":"-","flags":"-O---K","normalized":66}]}`

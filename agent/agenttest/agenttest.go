// SPDX-License-Identifier: AGPL-3.0-only

// Package agenttest runs a simulated ananas-agent for the tests of its callers (the backend in server/).
//
// The simulation is built from the real pieces: the operation registry (schema validation of the parameters,
// audit records), the HTTP server and mutual TLS 1.3. Only the handlers are replaced: they return canned
// results, which are checked against the result schemas of the contract when they are set. No host command
// is ever started.
package agenttest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/server"
	"github.com/81ondoz/ananas/agent/internal/testcerts"
	"github.com/81ondoz/ananas/agent/proto"
)

// ClientName is the common name of the client certificate the simulated agent accepts.
const ClientName = "ananas-api"

// AgentVersion is the version the simulated agent reports.
const AgentVersion = "0.0.0-test"

// Call is one audited request received by the simulated agent.
type Call struct {
	Op        string
	RequestID string
	User      string
	Params    json.RawMessage
	OK        bool
	ErrorCode string
}

// Agent is a running simulated agent.
type Agent struct {
	// URL is the base URL, for example "https://127.0.0.1:41233".
	URL string
	// CAPEM is the certificate of the CA that signed the server and client certificates.
	CAPEM []byte
	// ClientCertPEM and ClientKeyPEM are a client pair with common name ClientName.
	ClientCertPEM, ClientKeyPEM []byte
	// SampleEvery is the pause between two events of sys.metrics.stream, whatever interval the caller asks.
	SampleEvery time.Duration

	t        *testing.T
	ca       *testcerts.CA
	mem      *audit.Memory
	mu       sync.Mutex
	results  map[string]json.RawMessage
	handlers map[string]func(json.RawMessage) (any, error)
	errors   map[string]*apierr.Error
	streams  int
	content  []byte            // the file fs.read serves
	received map[string][]byte // bodies of binary "in" operations
}

// Start runs a simulated agent that answers every operation of the contract with a default result. It stops
// when the test ends.
func Start(t *testing.T) *Agent {
	t.Helper()
	ca := testcerts.NewCA(t, "anaNAS test CA")
	a := &Agent{
		t: t, ca: ca, mem: &audit.Memory{}, CAPEM: ca.PEM(), SampleEvery: 20 * time.Millisecond,
		received: map[string][]byte{}, results: map[string]json.RawMessage{}, handlers: map[string]func(json.RawMessage) (any, error){}, errors: map[string]*apierr.Error{},
	}
	a.ClientCertPEM, a.ClientKeyPEM = ca.Issue(ClientName, x509.ExtKeyUsageClientAuth, 24*time.Hour)

	reg := registry.New(a.mem)
	for _, name := range proto.OpNames() {
		schemas, err := proto.Op(name)
		if err != nil {
			t.Fatalf("agenttest: %v", err)
		}
		def, ok := defaults[name]
		_, base := proto.Files.ReadFile("ops/" + name + ".json")
		switch {
		case ok:
			a.SetResult(name, json.RawMessage(def))
		case base == nil:
			t.Fatalf("agenttest: no default result for %s", name)
		default:
			// An operation of an edition (proto.AddOps): its tests set a result or a handler; until then it fails.
			a.errors[name] = &apierr.Error{Code: apierr.Internal, Message: "agenttest: no result set for " + name}
		}
		op := registry.Op{Name: name}
		switch {
		case schemas.Stream:
			op.Stream = a.streamHandler(name)
		case schemas.Binary != "":
			op.Binary = a.binaryHandler(name, schemas.Binary)
		default:
			op.Handler = a.handler(name)
		}
		if err := reg.Register(op); err != nil {
			t.Fatalf("agenttest: %v", err)
		}
	}
	srv, err := server.New(reg, []string{ClientName}, AgentVersion)
	if err != nil {
		t.Fatalf("agenttest: %v", err)
	}
	certPEM, keyPEM := ca.Issue("ananas-agent", x509.ExtKeyUsageServerAuth, 24*time.Hour)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("agenttest: %v", err)
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    ca.Pool(),
	}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	a.URL = ts.URL
	return a
}

// IssueClient returns a client certificate and key, signed by the agent's CA, with another common name.
func (a *Agent) IssueClient(commonName string) (certPEM, keyPEM []byte) {
	return a.ca.Issue(commonName, x509.ExtKeyUsageClientAuth, 24*time.Hour)
}

// SetResult replaces the canned result of an operation. For a stream it is the event sent repeatedly. The
// value must match the result schema of the contract.
func (a *Agent) SetResult(op string, result any) {
	a.t.Helper()
	data, err := json.Marshal(result)
	if err != nil {
		a.t.Fatalf("agenttest: %s: %v", op, err)
	}
	schemas, err := proto.Op(op)
	if err != nil {
		a.t.Fatalf("agenttest: %v", err)
	}
	if err := proto.Validate(schemas.Result, data); err != nil {
		a.t.Fatalf("agenttest: result of %s does not match the contract: %v", op, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.results[op] = data
	delete(a.errors, op)
	delete(a.handlers, op)
}

// SetRawResult replaces the canned result without checking it, to simulate an agent that breaks the contract.
func (a *Agent) SetRawResult(op string, raw string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.results[op] = json.RawMessage(raw)
	delete(a.errors, op)
	delete(a.handlers, op)
}

// SetError makes an operation fail with the given contract error code.
func (a *Agent) SetError(op, code, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.errors[op] = &apierr.Error{Code: code, Message: message}
	delete(a.handlers, op)
}

// Calls returns the requests audited so far, accepted or rejected.
func (a *Agent) Calls() []Call {
	var out []Call
	for _, e := range a.mem.Entries() {
		out = append(out, Call{
			Op: e.Op, RequestID: e.RequestID, User: e.User, Params: e.Params, OK: e.OK, ErrorCode: e.ErrorCode,
		})
	}
	return out
}

// ActiveStreams returns how many streaming operations are running now.
func (a *Agent) ActiveStreams() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.streams
}

// SetHandler replaces the canned result of a non-stream operation with a function of the request parameters, for
// tests that need a result depending on the request or a count of the calls. It may be called while the agent is
// serving. The value it returns is checked against the result schema of the contract; an *apierr.Error is
// returned to the caller as is. SetResult, SetRawResult and SetError undo it.
func (a *Agent) SetHandler(op string, fn func(params json.RawMessage) (any, error)) {
	a.t.Helper()
	if schemas, err := proto.Op(op); err != nil || schemas.Stream {
		a.t.Fatalf("agenttest: SetHandler needs a non-stream operation of the contract: %s", op)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.handlers[op] = fn
	delete(a.errors, op)
}

// Fail is the error a SetHandler function returns to answer with an agent error code ("not_found", "busy"...),
// for packages outside agent/ that cannot import apierr.
func Fail(code, format string, args ...any) error {
	return apierr.New(code, format, args...)
}

func (a *Agent) custom(op string, fn func(json.RawMessage) (any, error), params json.RawMessage) (any, error) {
	v, err := fn(params)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, apierr.New(apierr.Internal, "agenttest: %v", err)
	}
	schemas, _ := proto.Op(op)
	if err := proto.Validate(schemas.Result, data); err != nil {
		return nil, apierr.New(apierr.Internal, "agenttest: result of %s does not match the contract: %v", op, err)
	}
	return json.RawMessage(data), nil
}

func (a *Agent) canned(op string) (json.RawMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e := a.errors[op]; e != nil {
		return nil, e
	}
	return a.results[op], nil
}

func (a *Agent) handler(name string) registry.Handler {
	return func(_ context.Context, params json.RawMessage) (any, error) {
		a.mu.Lock()
		fn := a.handlers[name]
		a.mu.Unlock()
		if fn != nil {
			return a.custom(name, fn, params)
		}
		res, err := a.canned(name)
		if err != nil {
			return nil, err
		}
		return res, nil
	}
}

func (a *Agent) streamHandler(name string) registry.StreamHandler {
	return func(ctx context.Context, params json.RawMessage, emit func(any) error) error {
		var p struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return fmt.Errorf("agenttest: %w", err)
		}
		a.mu.Lock()
		a.streams++
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.streams--
			a.mu.Unlock()
		}()
		for i := 0; p.Count == 0 || i < p.Count; i++ {
			res, err := a.canned(name)
			if err != nil {
				return err
			}
			if err := emit(res); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(a.SampleEvery):
			}
		}
		return nil
	}
}

// defaults holds one valid result per operation of the contract.
var defaults = map[string]string{
	"sys.info": `{"hostname":"testhost","kernel":"6.12.0-test","os":{"name":"Debian GNU/Linux","version":"13"},
		"uptime_seconds":3600,"cpu":{"model":"Test CPU","logical_cpus":4},"memory_total_bytes":8589934592,
		"zfs_version":"2.3.9","pve_version":"9.2.10","agent_version":"0.0.0-test","contract_version":"` +
		proto.ContractVersion + `","nas_pools":["testpool"],"nas_roots":["testpool"],"system":{"root_fs":"lvm","root_dataset":null}}`,
	"sys.services.status": `{"services":[
		{"name":"smbd","unit":"smbd.service","installed":true,"load_state":"loaded","active_state":"active",
		 "sub_state":"running","unit_file_state":"enabled"},
		{"name":"nfs-server","unit":"nfs-server.service","installed":true,"load_state":"loaded",
		 "active_state":"active","sub_state":"exited","unit_file_state":"enabled"},
		{"name":"wsdd2","unit":"wsdd2.service","installed":false,"load_state":"not-found",
		 "active_state":"inactive","sub_state":"dead","unit_file_state":""}]}`,
	"sys.metrics.stream": `{"time":"2026-11-14T10:00:00Z","interval_ms":2000,
		"cpu":{"usage_percent":12.5,"iowait_percent":0.5},"load":[0.5,0.4,0.3],
		"memory":{"total_bytes":8589934592,"available_bytes":4294967296,"swap_total_bytes":0,
		 "swap_free_bytes":0,"arc_bytes":1073741824},
		"network":[
		 {"interface":"vmbr0","rx_bytes":1000,"tx_bytes":2000,"rx_bytes_per_sec":10,"tx_bytes_per_sec":20},
		 {"interface":"veth101i0","rx_bytes":1,"tx_bytes":2,"rx_bytes_per_sec":0,"tx_bytes_per_sec":0},
		 {"interface":"tap100i0","rx_bytes":1,"tx_bytes":2,"rx_bytes_per_sec":0,"tx_bytes_per_sec":0},
		 {"interface":"fwbr101i0","rx_bytes":1,"tx_bytes":2,"rx_bytes_per_sec":0,"tx_bytes_per_sec":0}],
		"pools":[{"name":"testpool","read_bytes":100,"written_bytes":200,"read_ops":1,"write_ops":2,
		 "read_bytes_per_sec":5,"written_bytes_per_sec":6,"read_ops_per_sec":0.5,"write_ops_per_sec":1}]}`,
	"zfs.pool.status": `{"pools":[{"name":"testpool","state":"ONLINE","size_bytes":8053063680,
		"allocated_bytes":1048576,"free_bytes":8052015104,"fragmentation_percent":0,"capacity_percent":0,
		"error_count":0,"redundant":true,"status":null,"action":null,"scan":null,
		"vdevs":[{"name":"mirror-0","type":"mirror","state":"ONLINE","class":"normal","path":null,
		 "read_errors":0,"write_errors":0,"checksum_errors":0,"children":[
		  {"name":"sdb","type":"disk","state":"ONLINE","class":"normal","path":"/dev/sdb1","read_errors":0,
		   "write_errors":0,"checksum_errors":0,"children":[]},
		  {"name":"sdc","type":"disk","state":"ONLINE","class":"normal","path":"/dev/sdc1","read_errors":0,
		   "write_errors":0,"checksum_errors":0,"children":[]}]}]}]}`,
	"zfs.dataset.list":  `{"datasets":[]}`,
	"zfs.snapshot.list": `{"snapshots":[]}`,
	"zfs.dataset.lock":  `{"dataset":"testpool/team","lock_until":"2027-01-01T00:00:00Z"}`,
	"zfs.snapshot.diff": `{"snapshot":"testpool/team@a","dataset":"testpool/team","changes":[],"truncated":false}`,
	// A free disk, a disk with an old pool and an ext4 partition (wipeable, contract 1.11), and the system disk.
	"zfs.disk.list": `{"disks":[{"id":"scsi-0QEMU_QEMU_HARDDISK_drive-scsi3","dev":"/dev/sdd","size_bytes":8589934592,
		"model":"QEMU HARDDISK","serial":"drive-scsi3","free":true,"reason":null,"contents":[],"guests":[],"wipe_blocker":null},
		{"id":"scsi-0QEMU_QEMU_HARDDISK_drive-scsi4","dev":"/dev/sde","size_bytes":8589934592,"model":"QEMU HARDDISK",
		"serial":"drive-scsi4","free":false,"reason":"partitioned","contents":[{"dev":"/dev/sde1","type":"part",
		"size_bytes":4294967296,"fstype":"zfs_member","label":"oldpool","mountpoints":[]},{"dev":"/dev/sde2","type":"part",
		"size_bytes":4294967296,"fstype":"ext4","label":"photos","mountpoints":[]}],"guests":[],"wipe_blocker":null},
		{"id":"scsi-0QEMU_QEMU_HARDDISK_drive-scsi0","dev":"/dev/sda","size_bytes":34359738368,"model":"QEMU HARDDISK",
		"serial":"drive-scsi0","free":false,"reason":"system","contents":[{"dev":"/dev/sda3","type":"part","size_bytes":34000000000,
		"fstype":"LVM2_member","label":null,"mountpoints":[]},{"dev":"/dev/mapper/pve-root","type":"lvm","size_bytes":8589934592,
		"fstype":"ext4","label":null,"mountpoints":["/"]}],"guests":[],"wipe_blocker":"system"}]}`,
	"zfs.disk.wipe":       `{"id":"scsi-0QEMU_QEMU_HARDDISK_drive-scsi4","cleared":["/dev/sde1","/dev/sde2","/dev/sde"]}`,
	"users.accounts.list": `{"users":[],"groups":[],"high_uid":0,"high_gid":0}`,
	// (contract 1.12): the ransomware guard, off and with no incident.
	"guard.status":          `{"enabled":false,"rules":{"enabled":false,"shares":[]},"incidents":[],"cloud_paused":false,"canaries":[],"audit":{"mode":"off"},"worm":{"locked":0,"errors":[]}}`,
	"guard.apply":           `{"enabled":true,"shares":0,"canaries":[]}`,
	"guard.events":          `{"events":[],"last_seq":0}`,
	"guard.release":         `{"incident":"g1","account_enabled":false,"holds_released":[]}`,
	"zfs.pool.create":       `{"pool":"testpool"}`,
	"zfs.pool.attach":       `{"pool":"testpool"}`,
	"zfs.pool.replace":      `{"pool":"testpool"}`,
	"zfs.pool.scrub.start":  `{"pool":"testpool"}`,
	"zfs.pool.scrub.stop":   `{"pool":"testpool"}`,
	"zfs.dataset.create":    `{"dataset":"testpool/nas"}`,
	"zfs.dataset.update":    `{"dataset":"testpool/nas"}`,
	"zfs.dataset.destroy":   `{"dataset":"testpool/nas"}`,
	"zfs.snapshot.create":   `{"snapshot":"testpool/nas@manual"}`,
	"zfs.snapshot.destroy":  `{"snapshot":"testpool/nas@manual"}`,
	"zfs.snapshot.rollback": `{"snapshot":"testpool/nas@manual"}`,
	"zfs.snapshot.clone":    `{"dataset":"testpool/clone"}`,
	"smb.config.read":       `{"installed":true,"global":{"server role":"standalone server"},"shares":[]}`,
	"nfs.exports.read":      `{"installed":true,"exports":[]}`,
	"nfs.exports.apply":     `{"exports":0}`,
	"smb.config.apply":      `{"shares":0,"reloaded":true}`,
	"smb.share.prepare":     `{"dataset":"tank/nas","path":"/tank/nas","prepared":true}`,
	"smb.user.setpassword":  `{"name":"alice"}`,
	"smb.user.setenabled":   `{"name":"alice"}`,
	"smb.sessions.list":     `{"sessions":[]}`,
	"smb.session.kill":      `{"pid":2}`,
	"users.user.create":     `{"name":"alice","uid":2000}`,
	"users.user.update":     `{"name":"alice"}`,
	"users.user.delete":     `{"name":"alice"}`,
	"users.group.create":    `{"name":"family"}`,
	"users.group.delete":    `{"name":"family"}`,
	"fs.list": `{"path":"","entries":[{"name":"docs","type":"dir","size":4,"mtime":"2026-11-17T10:00:00Z","mode":"0770"},
		{"name":"a.txt","type":"file","size":6,"mtime":"2026-11-17T10:00:00Z","mode":"0660"}],"truncated":false}`,
	"fs.stat":          `{"name":"a.txt","path":"a.txt","type":"file","size":6,"mtime":"2026-11-17T10:00:00Z","mode":"0660"}`,
	"fs.search":        `{"entries":[],"truncated":false}`,
	"fs.mkdir":         `{"path":"docs/new"}`,
	"fs.move":          `{"path":"docs/b.txt"}`,
	"fs.delete":        `{"deleted":1,"permanent":false}`,
	"fs.recycle.empty": `{"removed":0}`,
	"fs.upload.status": `{"size":0}`,
	"fs.copy":          `{"job_id":"0123456789abcdef01234567","state":"running"}`,
	"fs.archive":       `{"job_id":"0123456789abcdef01234567","state":"running"}`,
	"fs.extract":       `{"job_id":"0123456789abcdef01234567","state":"running"}`,
	"fs.restore":       `{"job_id":"0123456789abcdef01234567","state":"running"}`,
	"fs.read":          `{"name":"a.txt","size":6,"mtime":"2026-11-17T10:00:00Z","offset":0,"length":6}`,
	"fs.thumbnail":     `{"type":"image/jpeg","width":16,"height":16,"size":11}`,
	"fs.write":         `{"path":"a.txt","size":6,"done":true}`,
	"jobs.list":        `{"jobs":[]}`,
	"jobs.status": `{"job":{"id":"0123456789abcdef01234567","kind":"fs.copy","dataset":"testpool/team","account":"alice",
		"state":"succeeded","progress":100,"message":"Done","created":"2026-11-17T10:00:00Z","lines":1},"lines":[]}`,
	"jobs.cancel": `{"job":{"id":"0123456789abcdef01234567","kind":"fs.copy","dataset":"testpool/team","account":"alice",
		"state":"cancelled","progress":10,"message":"","created":"2026-11-17T10:00:00Z","lines":1}}`,
	"cloud.oauth.start": `{"remote":"onedrive","auth_url":"https://login.example/authorize?state=x","redirect_prefix":"http://localhost:53682/",
		"expires_at":"2026-11-17T10:15:00Z"}`,
	"cloud.remote.create": `{"remote":"onedrive","type":"onedrive","state":"ready"}`,
	"cloud.remote.verify": `{"remote":"icloud","type":"iclouddrive","service":"drive","state":"ready"}`,
	"cloud.remote.list":   `{"remotes":[]}`,
	"cloud.remote.test":   `{"remote":"onedrive","ok":true,"total_bytes":1000,"used_bytes":10,"free_bytes":990}`,
	"cloud.remote.delete": `{"remote":"onedrive"}`,
	"cloud.task.apply": `{"task":{"id":"docs","remote":"onedrive","remote_path":"NAS/Docs","dataset":"testpool/team","path":"Docs",
		"account":"alice","mode":"push","include":[],"exclude":[],"max_delete":50,"versions_path":"NAS-versions/docs","presync_keep":7}}`,
	"cloud.task.delete":       `{"task":"docs"}`,
	"cloud.task.list":         `{"tasks":[]}`,
	"cloud.task.run":          `{"job_id":"0123456789abcdef01234567","state":"running","snapshot":"testpool/team@ananas-presync-docs-20261117T100000Z"}`,
	"cloud.backup.upload":     `{"job_id":"0123456789abcdef01234567","state":"running"}`,
	"ios.devices.list":        `{"tools_version":"1.4.0","devices":[]}`,
	"ios.pair.start":          `{"udid":"00008110-001A2B3C4D5E6F70","state":"pending","message":"accept the trust dialog"}`,
	"ios.pair.status":         `{"udid":"00008110-001A2B3C4D5E6F70","paired":false}`,
	"ios.backup.start":        `{"job_id":"0123456789abcdef01234567","state":"running","mode":"incremental"}`,
	"ios.backup.encryption":   `{"udid":"00008110-001A2B3C4D5E6F70","enabled":true}`,
	"ios.restore.start":       `{"job_id":"0123456789abcdef01234568","state":"running","clone":"tank/backup/ios/00008110-001A2B3C4D5E6F70/restore"}`,
	"sys.backup.put":          `{"name":"ananas-config-20261117T100000Z.anb","size":10,"sha256":"00","copies":["/var/lib/ananas/backup/ananas-config-20261117T100000Z.anb"]}`,
	"sys.backup.list":         `{"backups":[]}`,
	"sys.backup.get":          `{}`,
	"sys.sensors":             `{"sensors":[{"chip":"coretemp","label":"Package id 0","celsius":48,"high":80,"critical":100},{"chip":"nvme","label":"Composite","celsius":35}]}`,
	"sys.logs.read":           `{"source":"smbd","entries":[{"time":"2026-11-19T10:00:00Z","priority":6,"unit":"smbd.service","message":"smbd started"}]}`,
	"sys.nut.status":          `{"mode":"off","reachable":false,"on_battery":false,"low_battery":false}`,
	"sys.nut.apply":           `{"mode":"standalone","changed":[],"applied":true}`,
	"zfs.disk.smart":          `{"disk":"ata-DISK1","passed":true,"temperature_c":34,"power_on_hours":1000,"reallocated_sectors":0,"pending_sectors":0,"uncorrectable_sectors":0,"self_test":{"running":false}}`,
	"zfs.disk.smart.test":     `{"disk":"ata-DISK1","type":"short","started":true}`,
	"zfs.disk.spindown.apply": `{"changed":[],"disks":0}`,
	"zfs.pool.events":         `{"events":[],"last_eid":0}`,
	"net.status": `{"links":[{"name":"vmbr0","kind":"bridge","mac":"aa:00:00:00:00:01","state":"up","mtu":1500,"addresses":["192.168.10.200/24"],"spare":false},` +
		`{"name":"enp1s0","kind":"port","mac":"aa:00:00:00:00:01","state":"up","mtu":1500,"master":"vmbr0","addresses":[],"spare":false,"reason":"the management port"},` +
		`{"name":"ens19","kind":"port","mac":"aa:00:00:00:00:02","state":"down","mtu":1500,"addresses":[],"spare":true}],` +
		`"management":["enp1s0","vmbr0"],"agent_device":"vmbr1","model":{"name":"","exclusive":false,"multichannel":false,"bonds":[],"networks":[]},"pending":false,"dhcp_installed":true}`,
	"net.apply":   `{"changed":["/etc/ananas/net/state.json"],"pending":true,"revert_at":"2026-11-19T10:02:00Z","leases":{}}`,
	"net.confirm": `{"confirmed":true}`,
	"net.revert":  `{"reverted":true}`,
}

// SetContent sets the file fs.read serves: the bytes from offset, length bytes (0 = to the end).
func (a *Agent) SetContent(data []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.content = append([]byte(nil), data...)
}

// Received returns the bytes received so far by a binary "in" operation (fs.write), all calls concatenated.
func (a *Agent) Received(op string) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]byte(nil), a.received[op]...)
}

// binaryHandler answers a binary operation: an "in" one keeps the body and replies like a normal one; an "out"
// one replies the canned result as metadata, then the content set with SetContent (sliced for fs.read) or, for
// other operations, a few fixed bytes.
func (a *Agent) binaryHandler(name, kind string) registry.BinaryHandler {
	plain := a.handler(name)
	return func(ctx context.Context, params json.RawMessage, body io.Reader, open func(any) (io.Writer, error)) (any, error) {
		if kind == "in" {
			data, err := io.ReadAll(body)
			if err != nil {
				return nil, err
			}
			a.mu.Lock()
			a.received[name] = append(a.received[name], data...)
			a.mu.Unlock()
			return plain(ctx, params)
		}
		meta, err := plain(ctx, params)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		out := []byte("\xff\xd8thumbnail")
		if name == "fs.read" {
			var p struct{ Offset, Length int }
			_ = json.Unmarshal(params, &p)
			out = a.content[min(p.Offset, len(a.content)):]
			if p.Length > 0 && p.Length < len(out) {
				out = out[:p.Length]
			}
		}
		a.mu.Unlock()
		w, err := open(meta)
		if err != nil {
			return nil, err
		}
		_, err = w.Write(out)
		return nil, err
	}
}

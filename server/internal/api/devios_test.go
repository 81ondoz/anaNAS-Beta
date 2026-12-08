// SPDX-License-Identifier: AGPL-3.0-only

package api_test

// A simulated iPhone and iPad for the development server (TestDevServer) and the end-to-end tests of the Backup
// app: the iPhone trusts the host, the iPad asks to be paired (it answers "paired" a few seconds after the request)
// and its backups fail for lack of space; a backup runs for a few seconds with progress, then succeeds or fails.
// The encryption refuses the password "wrong-password". A restore of the iPhone succeeds (with the password
// "wrong-password" it fails as a wrong password), one of the iPad fails because Find My is on. The NAS pools are those
// of the simulated ZFS (tank, solo).

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/agent/proto"
)

const (
	devPhone = "00008110-001A2B3C4D5E6F70"
	devPad   = "00008027-000C25A63E91802E"
)

// devBackupFor is how long a simulated backup runs.
var devBackupFor = 4 * time.Second

func installDevIOS(a *agenttest.Agent) {
	var mu sync.Mutex
	pairAsked := map[string]time.Time{}
	paired := func(udid string) bool {
		at, ok := pairAsked[udid]
		return udid == devPhone || (ok && time.Since(at) > 3*time.Second)
	}
	seq := 0
	a.SetHandler("sys.info", func(json.RawMessage) (any, error) {
		return map[string]any{"hostname": "devhost", "kernel": "6.12.0-dev", "os": map[string]any{"name": "Debian GNU/Linux", "version": "13"},
			"uptime_seconds": 3600, "cpu": map[string]any{"model": "Dev CPU", "logical_cpus": 4}, "memory_total_bytes": 8 << 30,
			"zfs_version": "2.3.9", "pve_version": "9.2.10", "agent_version": agenttest.AgentVersion, "contract_version": proto.ContractVersion,
			"nas_pools": []string{"tank", "solo"}, "nas_roots": []string{"tank", "solo"},
			"system": map[string]any{"root_fs": "lvm", "root_dataset": nil}}, nil
	})
	a.SetHandler("ios.devices.list", func(json.RawMessage) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		return map[string]any{"tools_version": "1.4.0", "devices": []any{
			map[string]any{"udid": devPhone, "name": "Demo iPhone", "model": "iPhone15,2", "ios_version": "26.1", "paired": paired(devPhone)},
			map[string]any{"udid": devPad, "name": "Demo iPad", "model": "iPad13,1", "ios_version": "26.0.1", "paired": paired(devPad)},
		}}, nil
	})
	udidOf := func(raw json.RawMessage) string {
		var p struct {
			UDID string `json:"udid"`
		}
		_ = json.Unmarshal(raw, &p)
		return p.UDID
	}
	a.SetHandler("ios.pair.start", func(raw json.RawMessage) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		u := udidOf(raw)
		if paired(u) {
			return map[string]any{"udid": u, "state": "paired"}, nil
		}
		if _, ok := pairAsked[u]; !ok {
			pairAsked[u] = time.Now()
		}
		return map[string]any{"udid": u, "state": "pending", "message": "Accept the trust dialog on the device and enter its passcode"}, nil
	})
	a.SetHandler("ios.pair.status", func(raw json.RawMessage) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		u := udidOf(raw)
		return map[string]any{"udid": u, "paired": paired(u)}, nil
	})
	a.SetHandler("ios.backup.encryption", func(raw json.RawMessage) (any, error) {
		var p struct {
			UDID     string `json:"udid"`
			Enabled  bool   `json:"enabled"`
			Password string `json:"password"`
		}
		_ = json.Unmarshal(raw, &p)
		if p.Password == "wrong-password" {
			return nil, agenttest.Fail("exec_failed", "ErrorCode 207: the device refused the password")
		}
		return map[string]any{"udid": p.UDID, "enabled": p.Enabled}, nil
	})
	a.SetHandler("ios.backup.start", func(raw json.RawMessage) (any, error) {
		var p struct {
			UDID    string `json:"udid"`
			Dataset string `json:"dataset"`
			Full    bool   `json:"full"`
		}
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		seq++
		id := fmt.Sprintf("%024x", 0x105000+seq)
		mu.Unlock()
		mode := map[bool]string{true: "full", false: "incremental"}[p.Full]
		started := time.Now()
		status := func(state string, progress int, errLine string) map[string]any {
			now := time.Now().UTC().Format(time.RFC3339)
			lines := []any{map[string]any{"seq": 1, "time": now, "level": "info", "message": "Backup mode: " + mode}}
			j := map[string]any{"id": id, "kind": "ios.backup.start", "dataset": p.Dataset, "account": "ananas-svc", "state": state,
				"progress": progress, "message": "backup of the device", "created": started.UTC().Format(time.RFC3339), "lines": 1}
			if errLine != "" {
				j["error"] = map[string]string{"code": "exec_failed", "message": errLine}
				lines = append(lines, map[string]any{"seq": 2, "time": now, "level": "warning", "message": errLine})
				j["lines"] = 2
			}
			if state == "succeeded" {
				j["result"] = map[string]any{"udid": p.UDID, "mode": mode, "files": 1234}
			}
			return map[string]any{"job": j, "lines": lines}
		}
		devJobs.Store(id, status("running", 0, ""))
		go func() {
			steps := 8
			for i := 1; i <= steps; i++ {
				time.Sleep(devBackupFor / time.Duration(steps))
				devJobs.Store(id, status("running", min(99, i*100/steps), ""))
			}
			if p.UDID == devPad {
				devJobs.Store(id, status("failed", 60, "ErrorCode 105: Insufficient free disk space on drive to upload files"))
				return
			}
			devJobs.Store(id, status("succeeded", 100, ""))
		}()
		return map[string]any{"job_id": id, "state": "running", "mode": mode}, nil
	})
	// A restore runs like a backup: the iPhone's succeeds, one with the password "wrong-password" fails as a wrong
	// password, and the iPad's fails because Find My is on.
	a.SetHandler("ios.restore.start", func(raw json.RawMessage) (any, error) {
		var p struct {
			UDID     string `json:"udid"`
			Dataset  string `json:"dataset"`
			Version  string `json:"version"`
			Password string `json:"password"`
		}
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		seq++
		id := fmt.Sprintf("%024x", 0x105000+seq)
		mu.Unlock()
		clone := p.Dataset + "/restore"
		started := time.Now()
		wrong := p.Password == "wrong-password"
		status := func(state string, progress int, errLine, reason string) map[string]any {
			now := time.Now().UTC().Format(time.RFC3339)
			lines := []any{map[string]any{"seq": 1, "time": now, "level": "info", "message": "Restore of " + p.Version}}
			j := map[string]any{"id": id, "kind": "ios.restore.start", "dataset": clone, "account": "ananas-svc", "state": state,
				"progress": progress, "message": "restore to the device", "created": started.UTC().Format(time.RFC3339), "lines": 1}
			if errLine != "" {
				j["error"] = map[string]string{"code": "exec_failed", "message": errLine}
				j["result"] = map[string]any{"udid": p.UDID, "version": p.Version, "reason": reason}
				lines = append(lines, map[string]any{"seq": 2, "time": now, "level": "warning", "message": errLine})
				j["lines"] = 2
			}
			if state == "succeeded" {
				j["result"] = map[string]any{"udid": p.UDID, "version": p.Version, "rebooting": true}
			}
			return map[string]any{"job": j, "lines": lines}
		}
		devJobs.Store(id, status("running", 0, "", ""))
		go func() {
			steps := 8
			for i := 1; i <= steps; i++ {
				time.Sleep(devBackupFor / time.Duration(steps))
				devJobs.Store(id, status("running", min(99, i*100/steps), "", ""))
			}
			switch {
			case p.UDID == devPad:
				devJobs.Store(id, status("failed", 10, "ErrorCode 211: Find My must be turned off before restoring", "find_my"))
			case wrong:
				devJobs.Store(id, status("failed", 5, "ErrorCode 207: Invalid backup password", "password"))
			default:
				devJobs.Store(id, status("succeeded", 100, "", ""))
			}
		}()
		return map[string]any{"job_id": id, "state": "running", "clone": clone}, nil
	})
}

// TestDevIOSSimulation walks the simulated devices through the API, so the development server and the end-to-end
// tests meet only answers the contract allows.
func TestDevIOSSimulation(t *testing.T) {
	old := devBackupFor
	devBackupFor = 200 * time.Millisecond
	defer func() { devBackupFor = old }()
	e := newEnv(t, nil)
	installDevZFS(e.agent)
	installDevFS(e.agent)
	installDevIOS(e.agent)
	e.setup()
	a := e.admin()
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil))
	for _, u := range []string{devPhone, devPad} {
		a.expect(200, a.do("PUT", "/api/v1/backup/ios/devices/"+u, map[string]any{"pool": "tank", "keep": 5, "stale_days": 7}))
	}
	if r := a.do("POST", "/api/v1/backup/ios/devices/"+devPad+"/backup", nil); r.code() != "not_paired" {
		t.Fatalf("iPad before pairing: %d %s", r.status, r.body)
	}
	a.expect(200, a.do("POST", "/api/v1/backup/ios/devices/"+devPad+"/pair", nil))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+devPhone+"/backup", nil))
	waitFor(t, "the iPhone backup", func() bool { return e.iosField(devPhone, "last_state") == "succeeded" })
	var vl struct {
		Versions []any `json:"versions"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices/"+devPhone+"/versions", nil)).into(t, &vl)
	if len(vl.Versions) != 1 {
		t.Fatalf("versions: %+v", vl)
	}
	if r := a.do("PUT", "/api/v1/backup/ios/devices/"+devPhone+"/encryption", map[string]any{"enabled": false, "password": "wrong-password"}); r.code() != "device_refused" {
		t.Fatalf("wrong password: %d %s", r.status, r.body)
	}
	a.expect(200, a.do("PUT", "/api/v1/backup/ios/devices/"+devPhone+"/encryption", map[string]any{"enabled": true, "password": "a dev password"}))
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil))

	// The restore of the version just made: it succeeds, then a wrong password fails with its reason.
	var ver struct {
		Versions []struct {
			Snapshot string `json:"snapshot"`
		} `json:"versions"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices/"+devPhone+"/versions", nil)).into(t, &ver)
	restore := map[string]any{"version": ver.Versions[0].Snapshot, "confirm_name": "Demo iPhone", "password": "a dev password"}
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+devPhone+"/restore", restore))
	waitFor(t, "the iPhone restore", func() bool { return e.iosField(devPhone, "last_state") == "succeeded" })
	restore["password"] = "wrong-password"
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+devPhone+"/restore", restore))
	waitFor(t, "the wrong password", func() bool { return e.iosField(devPhone, "last_reason") == "password" })
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil))
}

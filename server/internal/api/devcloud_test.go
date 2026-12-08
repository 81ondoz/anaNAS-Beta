// SPDX-License-Identifier: AGPL-3.0-only

package api_test

// A small simulated cloud for the development server (TestDevServer) and the end-to-end tests of the Cloud
// app: accounts that sign in without a provider (an OAuth paste needs "code=" in the address; iCloud asks
// for a code, and "000000" is refused), tasks kept in memory, runs that end at once with a preview, a conflict
// or a transfer count, and configuration backups kept in memory.

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
)

// devJobs holds the jobs.status answers of the simulated cloud (the dev file system answers the others).
var devJobs sync.Map

type devCloud struct {
	mu      sync.Mutex
	remotes map[string]map[string]any
	tasks   map[string]json.RawMessage
	backups []map[string]any
	seq     int
}

func (c *devCloud) job(kind, dataset string, result any) map[string]any {
	c.seq++
	id := fmt.Sprintf("%024x", 0xc10d000+c.seq)
	res, _ := json.Marshal(result)
	devJobs.Store(id, map[string]any{"job": map[string]any{"id": id, "kind": kind, "dataset": dataset, "account": "admin",
		"state": "succeeded", "progress": 100, "message": "Done", "created": time.Now().UTC().Format(time.RFC3339), "lines": 2,
		"result": json.RawMessage(res)},
		"lines": []any{
			map[string]any{"seq": 1, "time": time.Now().UTC().Format(time.RFC3339), "level": "info", "message": "3 of 3 files, 0 deleted"},
			map[string]any{"seq": 2, "time": time.Now().UTC().Format(time.RFC3339), "level": "info", "message": "Done"},
		}})
	return map[string]any{"job_id": id, "state": "running"}
}

func installDevCloud(a *agenttest.Agent) {
	c := &devCloud{remotes: map[string]map[string]any{}, tasks: map[string]json.RawMessage{}}
	type p struct {
		Remote, Type, RedirectURL, Service, Code, Task, Name string
		Replace, DryRun, Resync                              bool
		Remotes                                              []string
	}
	parse := func(raw json.RawMessage) p {
		var x struct {
			Remote      string   `json:"remote"`
			Type        string   `json:"type"`
			RedirectURL string   `json:"redirect_url"`
			Service     string   `json:"service"`
			Code        string   `json:"code"`
			Task        string   `json:"task"`
			Name        string   `json:"name"`
			Replace     bool     `json:"replace"`
			DryRun      bool     `json:"dry_run"`
			Resync      bool     `json:"resync"`
			Remotes     []string `json:"remotes"`
		}
		_ = json.Unmarshal(raw, &x)
		return p{x.Remote, x.Type, x.RedirectURL, x.Service, x.Code, x.Task, x.Name, x.Replace, x.DryRun, x.Resync, x.Remotes}
	}
	handle := func(op string, fn func(p, json.RawMessage) (any, error)) {
		a.SetHandler(op, func(raw json.RawMessage) (any, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			return fn(parse(raw), raw)
		})
	}
	ready := func(x p, typ, service string) map[string]any {
		now := time.Now().UTC()
		r := map[string]any{"remote": x.Remote, "type": typ, "state": "ready", "authenticated_at": now.Format(time.RFC3339)}
		if typ == "iclouddrive" {
			r["service"] = service
			r["session_expires_at"] = now.Add(30 * 24 * time.Hour).Format(time.RFC3339)
		}
		c.remotes[x.Remote] = r
		return r
	}
	handle("cloud.oauth.start", func(x p, _ json.RawMessage) (any, error) {
		return map[string]any{"remote": x.Remote, "auth_url": "https://login.example.invalid/authorize?client_id=dev&state=dev",
			"redirect_prefix": "http://localhost:53682/", "expires_at": time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339)}, nil
	})
	handle("cloud.remote.create", func(x p, _ json.RawMessage) (any, error) {
		if _, ok := c.remotes[x.Remote]; ok && !x.Replace {
			return nil, agenttest.Fail("already_exists", "the cloud account %s exists already", x.Remote)
		}
		switch x.Type {
		case "onedrive", "drive":
			if !strings.Contains(x.RedirectURL, "code=") {
				return nil, agenttest.Fail("invalid_params", "paste the whole address the browser landed on (it starts with http://localhost:53682/)")
			}
			return ready(x, x.Type, ""), nil
		case "iclouddrive":
			service := x.Service
			if service == "" {
				service = "drive"
			}
			c.remotes[x.Remote] = map[string]any{"remote": x.Remote, "type": "iclouddrive", "service": service, "state": "pending_code"}
			return map[string]any{"remote": x.Remote, "type": "iclouddrive", "state": "pending_code",
				"question": "Two-factor authentication: enter your 2FA code or type 'sms' for a text message"}, nil
		}
		return ready(x, x.Type, ""), nil
	})
	handle("cloud.remote.verify", func(x p, _ json.RawMessage) (any, error) {
		r, ok := c.remotes[x.Remote]
		if !ok || r["state"] != "pending_code" {
			return nil, agenttest.Fail("busy", "no sign-in waits for a code for %s: start it again", x.Remote)
		}
		if x.Code == "000000" {
			return nil, agenttest.Fail("forbidden", "iCloud refused the sign-in: wrong code")
		}
		service, _ := r["service"].(string)
		return ready(x, "iclouddrive", service), nil
	})
	handle("cloud.remote.list", func(p, json.RawMessage) (any, error) {
		out := []any{}
		for _, r := range c.remotes {
			out = append(out, r)
		}
		return map[string]any{"remotes": out}, nil
	})
	handle("cloud.remote.test", func(x p, _ json.RawMessage) (any, error) {
		if _, ok := c.remotes[x.Remote]; !ok {
			return nil, agenttest.Fail("not_found", "no cloud account %s", x.Remote)
		}
		return map[string]any{"remote": x.Remote, "ok": true, "total_bytes": int64(1) << 40, "used_bytes": int64(312) << 30, "free_bytes": int64(712) << 30}, nil
	})
	handle("cloud.remote.delete", func(x p, _ json.RawMessage) (any, error) {
		delete(c.remotes, x.Remote)
		return map[string]any{"remote": x.Remote}, nil
	})
	handle("cloud.task.apply", func(_ p, raw json.RawMessage) (any, error) {
		var in struct {
			Task map[string]any `json:"task"`
		}
		_ = json.Unmarshal(raw, &in)
		if in.Task["presync_keep"] == nil || in.Task["presync_keep"] == float64(0) {
			in.Task["presync_keep"] = 7
		}
		if in.Task["mode"] == "bisync" && (in.Task["conflict"] == nil || in.Task["conflict"] == "") {
			in.Task["conflict"] = "newer"
		}
		for _, k := range []string{"include", "exclude"} {
			if in.Task[k] == nil {
				in.Task[k] = []any{}
			}
		}
		data, _ := json.Marshal(in.Task)
		c.tasks[in.Task["id"].(string)] = data
		return map[string]any{"task": json.RawMessage(data)}, nil
	})
	handle("cloud.task.list", func(p, json.RawMessage) (any, error) {
		out := []json.RawMessage{}
		for _, t := range c.tasks {
			out = append(out, t)
		}
		return map[string]any{"tasks": out}, nil
	})
	handle("cloud.task.delete", func(x p, _ json.RawMessage) (any, error) {
		delete(c.tasks, x.Task)
		return map[string]any{"task": x.Task}, nil
	})
	handle("cloud.task.run", func(x p, _ json.RawMessage) (any, error) {
		raw, ok := c.tasks[x.Task]
		if !ok {
			return nil, agenttest.Fail("not_found", "no task %s", x.Task)
		}
		var t struct{ Dataset, Mode string }
		_ = json.Unmarshal(raw, &t)
		result := map[string]any{"dry_run": x.DryRun, "transfers": 3, "bytes": 3 << 20, "deletes": 0, "errors": 0, "conflicts": []string{}}
		switch {
		case x.DryRun:
			result["preview"] = []map[string]string{{"action": "copy", "path": "Docs/report.pdf"}, {"action": "copy", "path": "Photos/2026/IMG_0001.HEIC"},
				{"action": "delete", "path": "Docs/old-draft.txt"}}
		case t.Mode == "bisync" && !x.Resync:
			result["conflicts"] = []string{"Docs/shared.txt"}
		}
		snapshot := ""
		if !x.DryRun {
			snapshot = t.Dataset + "@ananas-presync-" + x.Task + "-" + time.Now().UTC().Format("20060102T150405Z")
		}
		started := c.job("cloud.task.run", t.Dataset, result)
		started["snapshot"] = snapshot
		return started, nil
	})
	handle("cloud.backup.upload", func(x p, _ json.RawMessage) (any, error) {
		return c.job("cloud.backup.upload", "", map[string]any{"dry_run": false, "transfers": len(x.Remotes), "bytes": 1 << 16, "deletes": 0, "errors": 0, "conflicts": []string{}}), nil
	})
	handle("sys.backup.list", func(p, json.RawMessage) (any, error) {
		return map[string]any{"backups": c.backups}, nil
	})
	a.SetHandler("sys.backup.put", func(raw json.RawMessage) (any, error) {
		var x struct{ Name string }
		_ = json.Unmarshal(raw, &x)
		c.mu.Lock()
		defer c.mu.Unlock()
		copies := []string{"/var/lib/ananas/backup/" + x.Name, "/tank/.ananas-config/" + x.Name}
		c.backups = append([]map[string]any{{"name": x.Name, "size": 65536, "time": time.Now().UTC().Format(time.RFC3339), "copies": copies}}, c.backups...)
		return map[string]any{"name": x.Name, "size": 65536, "sha256": strings.Repeat("0", 64), "copies": copies}, nil
	})
}

// TestDevCloudSimulation walks the simulated cloud through the API, so the development server and the
// end-to-end tests meet only answers the contract allows.
func TestDevCloudSimulation(t *testing.T) {
	e := newEnv(t, nil)
	installDevFS(e.agent)
	installDevCloud(e.agent)
	e.setup()
	a := e.admin()
	a.expect(200, a.do("POST", "/api/v1/cloudsync/remotes/oauth", map[string]any{"id": "onedrive", "type": "onedrive"}))
	if r := a.do("POST", "/api/v1/cloudsync/remotes", map[string]any{"id": "onedrive", "type": "onedrive", "label": "OneDrive",
		"redirect_url": "http://localhost:53682/?state=dev"}); r.status != 400 {
		t.Fatalf("a paste without code: %d", r.status)
	}
	a.expect(201, a.do("POST", "/api/v1/cloudsync/remotes", map[string]any{"id": "onedrive", "type": "onedrive", "label": "OneDrive",
		"redirect_url": "http://localhost:53682/?code=abc&state=dev", "recovery": true}))
	a.expect(201, a.do("POST", "/api/v1/cloudsync/remotes", map[string]any{"id": "icloud", "type": "iclouddrive", "label": "iCloud",
		"apple_id": "me@example.com", "password": "pw"}))
	if r := a.do("POST", "/api/v1/cloudsync/remotes/icloud/code", map[string]any{"code": "000000"}); r.status != 403 {
		t.Fatalf("a refused code: %d", r.status)
	}
	a.expect(200, a.do("POST", "/api/v1/cloudsync/remotes/icloud/code", map[string]any{"code": "123456"}))
	a.expect(200, a.do("GET", "/api/v1/cloudsync/remotes", nil))
	a.expect(200, a.do("POST", "/api/v1/cloudsync/remotes/onedrive/test", nil))
	a.expect(201, a.do("POST", "/api/v1/cloudsync/tasks", map[string]any{"id": "two", "label": "Two-way", "remote": "onedrive",
		"remote_path": "Two", "dataset": "tank/nas", "path": "docs", "account": "admin", "mode": "bisync", "max_delete": 50}))
	a.expect(202, a.do("POST", "/api/v1/cloudsync/tasks/two/dryrun", nil))
	waitFor(t, "the dry run", func() bool { return e.taskField("two", "dry_run_ok") == "1" })
	a.expect(202, a.do("POST", "/api/v1/cloudsync/tasks/two/run", nil))
	var c struct{ Conflicts []struct{ Path string } }
	waitFor(t, "the conflict", func() bool {
		a.expect(200, a.do("GET", "/api/v1/cloudsync/tasks/two/conflicts", nil)).into(t, &c)
		return len(c.Conflicts) == 1
	})
	a.expect(200, a.do("GET", "/api/v1/cloudsync/tasks", nil))
	a.expect(204, a.do("PUT", "/api/v1/cloudsync/backup/passphrase", map[string]any{"passphrase": "a long backup passphrase"}))
	a.expect(200, a.do("POST", "/api/v1/cloudsync/backup/run", nil))
	a.expect(200, a.do("GET", "/api/v1/cloudsync/backup", nil))
}

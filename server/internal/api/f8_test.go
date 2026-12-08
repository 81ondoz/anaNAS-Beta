// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/system"
)

// smtpSink is a minimal SMTP server with STARTTLS and AUTH PLAIN: every message it accepts goes to the channel,
// prefixed with the AUTH PLAIN credentials it was given.
func smtpSink(t *testing.T) (addr string, mails chan string, pool *x509.CertPool) {
	t.Helper()
	ts := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(ts.Close)
	pool = x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	conf := &tls.Config{Certificates: ts.TLS.Certificates}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	mails = make(chan string, 10)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSMTP(c, conf, mails)
		}
	}()
	return ln.Addr().String(), mails, pool
}

func serveSMTP(c net.Conn, conf *tls.Config, mails chan<- string) {
	var conn net.Conn = c
	defer func() { conn.Close() }()
	rd := bufio.NewReader(conn)
	say := func(s string) { fmt.Fprint(conn, s+"\r\n") }
	say("220 sink ESMTP")
	secure, auth := false, ""
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			if secure {
				say("250-sink\r\n250 AUTH PLAIN")
			} else {
				say("250-sink\r\n250 STARTTLS")
			}
		case cmd == "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(c, conf)
			if tc.Handshake() != nil {
				return
			}
			conn, rd, secure = tc, bufio.NewReader(tc), true
		case strings.HasPrefix(cmd, "AUTH PLAIN "):
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line)[len("AUTH PLAIN "):])
			auth = string(raw)
			say("235 ok")
		case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
			say("250 ok")
		case cmd == "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := rd.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			mails <- "AUTH " + auth + "\n" + b.String()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("502 no")
		}
	}
}

func (e *env) countEvents(typ string) int {
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ?`, typ).Scan(&n)
	return n
}

type hit struct {
	path   string
	header http.Header
	body   []byte
}

func TestNotificationChannels(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	hits := make(chan hit, 20)
	var hookFails atomic.Int32
	hookFails.Store(1) // the webhook fails once: the delivery is retried
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(r.URL.Path, "/hook") && hookFails.Add(-1) >= 0 {
			w.WriteHeader(500)
			return
		}
		hits <- hit{r.URL.Path, r.Header.Clone(), body}
	}))
	defer stub.Close()
	smtpAddr, mails, pool := smtpSink(t)
	e.notify.TLS = &tls.Config{RootCAs: pool}
	_, port, _ := net.SplitHostPort(smtpAddr)
	var portN int
	fmt.Sscan(port, &portN)

	const tgToken = "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	secrets := []string{"smtp-secret-pw", tgToken, "tk_ntfysecret", "hmac-key"}
	for _, ch := range []map[string]any{
		{"id": "mail", "type": "email", "label": "Mail", "secret": secrets[0], "config": map[string]any{"host": "127.0.0.1", "port": portN,
			"security": "starttls", "username": "nas", "from": "nas@example.com", "to": []string{"me@example.com"}}},
		{"id": "tg", "type": "telegram", "label": "Telegram", "secret": secrets[1], "config": map[string]any{"api_url": stub.URL, "chat_id": "12345"}},
		{"id": "ntfy", "type": "ntfy", "label": "ntfy", "secret": secrets[2], "config": map[string]any{"server_url": stub.URL, "topic": "ananas"}},
		{"id": "hook", "type": "webhook", "label": "Hook", "secret": secrets[3], "config": map[string]any{"url": stub.URL + "/hook"}},
	} {
		r := a.expect(201, a.do("POST", "/api/v1/notifications/channels", ch))
		if !strings.Contains(string(r.body), `"has_secret":true`) || strings.Contains(string(r.body), ch["secret"].(string)) {
			t.Fatalf("channel reply: %s", r.body)
		}
	}
	for _, bad := range []map[string]any{
		{"id": "tg2", "type": "telegram", "label": "x", "secret": "not a token", "config": map[string]any{"chat_id": "1"}},
		{"id": "m2", "type": "email", "label": "x", "config": map[string]any{"host": "mail", "security": "starttls", "from": "a@b.c"}},
		{"id": "h2", "type": "webhook", "label": "x", "config": map[string]any{"url": "ftp://x/y"}},
		{"id": "h3", "type": "webhook", "label": "x", "config": map[string]any{"url": "http://u:p@x/y"}},
		{"id": "m3", "type": "email", "label": "x", "config": map[string]any{"host": "mail", "security": "starttls", "from": "a@b.c\r\nBcc: x@y.z", "to": []string{"a@b.c"}}},
		{"id": "Bad", "type": "webhook", "label": "x", "config": map[string]any{"url": "http://x/y"}},
	} {
		if r := a.do("POST", "/api/v1/notifications/channels", bad); r.status != 400 {
			t.Fatalf("%v: HTTP %d %s", bad, r.status, r.body)
		}
	}
	list := a.expect(200, a.do("GET", "/api/v1/notifications/channels", nil))
	var dump string
	_ = e.db.QueryRow(`SELECT group_concat(id || type || label || config, '|') FROM notify_channels`).Scan(&dump)
	for _, s := range secrets {
		if strings.Contains(string(list.body), s) || strings.Contains(dump, s) {
			t.Fatalf("secret %q returned or stored in clear", s)
		}
	}
	v := e.viewer()
	if r := v.do("GET", "/api/v1/notifications/channels", nil); r.status != 403 {
		t.Fatalf("a user saw the channels: %d", r.status)
	}

	a.expect(200, a.do("PUT", "/api/v1/notifications/rules/pool-degraded", map[string]any{"pattern": "storage.pool.degraded",
		"min_severity": "warning", "channels": []string{"mail", "tg", "ntfy", "hook"}, "enabled": true, "rate_minutes": 60}))
	if r := a.do("PUT", "/api/v1/notifications/rules/pool-degraded", map[string]any{"pattern": "bad pattern!", "channels": []string{}}); r.status != 400 {
		t.Fatalf("bad pattern: %d", r.status)
	}
	if r := a.do("POST", "/api/v1/notifications/rules", map[string]any{"id": "x", "pattern": "*", "channels": []string{"nope"}}); r.status != 400 {
		t.Fatalf("unknown channel: %d", r.status)
	}
	ctx := context.Background()
	_ = e.events.Add(ctx, eventlog.Warning, "storage.pool.degraded", "system", eventlog.Object{Type: "pool", ID: "testpool"}, "Pool testpool is DEGRADED", nil)

	got := map[string]hit{}
	var mail string
	deadline := time.After(5 * time.Second)
	for len(got) < 3 || mail == "" {
		select {
		case h := <-hits:
			got[h.path] = h
		case mail = <-mails:
		case <-deadline:
			t.Fatalf("deliveries: %d http, mail %v", len(got), mail != "")
		}
	}
	if tg, ok := got["/bot"+tgToken+"/sendMessage"]; !ok || !strings.Contains(string(tg.body), `"chat_id":"12345"`) {
		t.Fatalf("telegram: %+v", got)
	}
	if n := got["/ananas"]; n.header.Get("Authorization") != "Bearer tk_ntfysecret" || !strings.Contains(n.header.Get("Title"), "storage.pool.degraded") ||
		!strings.Contains(string(n.body), "Pool testpool is DEGRADED") {
		t.Fatalf("ntfy: %+v", n)
	}
	hook := got["/hook"]
	m := hmac.New(sha256.New, []byte("hmac-key"))
	m.Write(hook.body)
	if hook.header.Get("X-anaNAS-Signature") != "sha256="+hex.EncodeToString(m.Sum(nil)) || !strings.Contains(string(hook.body), `"type":"storage.pool.degraded"`) {
		t.Fatalf("webhook: %+v", hook)
	}
	if !strings.Contains(mail, "\x00nas\x00smtp-secret-pw") || !strings.Contains(mail, "Pool testpool is DEGRADED") || !strings.Contains(mail, "To: <me@example.com>") {
		t.Fatalf("mail: %q", mail)
	}
	waitFor(t, "the webhook delivery after one retry", func() bool {
		var attempts int
		_ = e.db.QueryRow(`SELECT attempts FROM notify_deliveries WHERE channel = 'hook' AND state = 'sent'`).Scan(&attempts)
		return attempts == 2
	})

	// The rule is rate limited: a second event reaches the centre but no channel.
	_ = e.events.Add(ctx, eventlog.Error, "storage.pool.degraded", "system", eventlog.Object{Type: "pool", ID: "testpool"}, "Pool testpool is FAULTED", nil)
	select {
	case h := <-hits:
		t.Fatalf("rate limit ignored: %s", h.path)
	case <-mails:
		t.Fatal("rate limit ignored for e-mail")
	case <-time.After(300 * time.Millisecond):
	}

	var centre struct {
		Items []struct {
			ID   int64
			Read bool
		}
		Unread int
	}
	waitFor(t, "two items", func() bool {
		v.expect(200, v.do("GET", "/api/v1/notifications", nil)).into(t, &centre)
		return centre.Unread == 2
	})
	v.expect(204, v.do("POST", "/api/v1/notifications/read", map[string]any{"ids": []int64{centre.Items[0].ID}}))
	v.expect(200, v.do("GET", "/api/v1/notifications?unread=true", nil)).into(t, &centre)
	if centre.Unread != 1 || len(centre.Items) != 1 {
		t.Fatalf("after one read: %+v", centre)
	}
	v.expect(204, v.do("POST", "/api/v1/notifications/read", map[string]any{"all": true}))
	if r := v.do("POST", "/api/v1/notifications/read", map[string]any{}); r.status != 400 {
		t.Fatalf("empty read: %d", r.status)
	}
	a.expect(200, a.do("GET", "/api/v1/notifications", nil)).into(t, &centre)
	if centre.Unread != 2 {
		t.Fatalf("read state is per user: %+v", centre)
	}

	var test struct {
		Sent  bool
		Error string
	}
	a.expect(200, a.do("POST", "/api/v1/notifications/channels/hook/test", nil)).into(t, &test)
	if !test.Sent {
		t.Fatalf("test: %+v", test)
	}
	// A secret is kept when absent and the type cannot change.
	a.expect(200, a.do("PUT", "/api/v1/notifications/channels/ntfy", map[string]any{"label": "ntfy 2", "config": map[string]any{"server_url": stub.URL, "topic": "ananas"}}))
	if r := a.do("PUT", "/api/v1/notifications/channels/ntfy", map[string]any{"type": "webhook", "label": "x", "config": map[string]any{"url": stub.URL}}); r.status != 400 {
		t.Fatalf("type change: %d", r.status)
	}
	a.expect(204, a.do("DELETE", "/api/v1/notifications/channels/ntfy", nil))
	var rules struct {
		Rules []struct {
			ID       string
			Channels []string
		}
	}
	a.expect(200, a.do("GET", "/api/v1/notifications/rules", nil)).into(t, &rules)
	for _, r := range rules.Rules {
		if r.ID == "pool-degraded" && strings.Join(r.Channels, ",") != "mail,tg,hook" {
			t.Fatalf("channels after delete: %v", r.Channels)
		}
	}
	if len(rules.Rules) < 10 {
		t.Fatalf("default rules: %d", len(rules.Rules))
	}
}

func TestMonitor(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.SetRawResult("zfs.disk.list", `{"disks":[{"id":"scsi-0QEMU_QEMU_HARDDISK_drive-scsi3","dev":"/dev/sdd","size_bytes":1,"model":null,"serial":null,"free":false,"reason":"partitioned","contents":[],"guests":[],"wipe_blocker":null}]}`)
	ctx := context.Background()
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC) // a Sunday and the 1st: the long self-test day
	e.system.Now = func() time.Time { return at }
	e.system.Tick(ctx)
	var samples int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM smart_history`).Scan(&samples)
	if samples != 1 || !strings.Contains(lastParams(t, e, "zfs.disk.smart.test"), `"type":"long"`) {
		t.Fatalf("daily tasks: %d samples", samples)
	}
	if len(callsOf(e, "zfs.pool.scrub.start")) != 0 {
		t.Fatal("a new pool was scrubbed at once")
	}

	// A disk is removed; the pool degrades, fills up and its last scrub found errors.
	e.agent.SetRawResult("zfs.pool.events", `{"events":[{"eid":7,"time":"2026-11-01T12:00:30Z","class":"resource.fs.zfs.statechange",
		"pool":"testpool","vdev_path":"/dev/sdc1","vdev_state":"REMOVED"}],"last_eid":7}`)
	e.agent.SetRawResult("zfs.pool.status", `{"pools":[{"name":"testpool","state":"DEGRADED","size_bytes":100,"allocated_bytes":85,
		"free_bytes":15,"fragmentation_percent":0,"capacity_percent":85,"error_count":0,"redundant":true,"status":null,"action":null,
		"scan":{"function":"scrub","state":"finished","start_time":10,"end_time":100,"errors":3,"examined_bytes":1,"to_examine_bytes":1},
		"vdevs":[]}]}`)
	e.agent.SetRawResult("sys.sensors", `{"sensors":[{"chip":"coretemp","label":"Package id 0","celsius":85,"high":80}]}`)
	for i := 0; i < 2; i++ { // twice: every event once
		e.system.Tick(ctx)
	}
	for typ, want := range map[string]int{"storage.disk.removed": 1, "storage.pool.degraded": 1, "storage.pool.capacity": 1,
		"storage.scrub.errors": 1, "system.temperature.high": 1} {
		if n := e.countEvents(typ); n != want {
			t.Fatalf("%s: %d events, want %d", typ, n, want)
		}
	}
	// The host rebooted: the queue starts again; what was seen is skipped.
	e.agent.SetRawResult("zfs.pool.events", `{"events":[{"eid":1,"time":"2026-11-01T12:00:10Z","class":"resource.fs.zfs.statechange",
		"pool":"testpool","vdev_path":"/dev/sdc1","vdev_state":"REMOVED"},{"eid":2,"time":"2026-11-01T12:05:00Z",
		"class":"resource.fs.zfs.statechange","pool":"testpool","vdev_path":"/dev/sdb1","vdev_state":"FAULTED"}],"last_eid":2}`)
	e.system.Tick(ctx)
	if n := e.countEvents("storage.disk.removed"); n != 2 {
		t.Fatalf("after the reboot: %d removals", n)
	}

	// The next day the disk has reallocated sectors.
	at = at.AddDate(0, 0, 1)
	e.agent.SetResult("zfs.disk.smart", map[string]any{"disk": "ata-DISK1", "passed": true, "reallocated_sectors": 8, "pending_sectors": 0,
		"uncorrectable_sectors": 0, "self_test": map[string]any{"running": false}})
	e.system.Tick(ctx)
	if e.countEvents("storage.smart.worse") != 1 {
		t.Fatal("no SMART warning")
	}
	// Thirty days after the pool was first seen, the scheduled scrub starts.
	at = at.AddDate(0, 0, 30)
	e.system.Tick(ctx)
	if len(callsOf(e, "zfs.pool.scrub.start")) != 1 || e.countEvents("storage.scrub.scheduled") != 1 {
		t.Fatal("no scheduled scrub")
	}
	// The default rules put the warnings in the notification centre.
	a := e.admin()
	var centre struct{ Unread int }
	waitFor(t, "centre items", func() bool {
		a.expect(200, a.do("GET", "/api/v1/notifications", nil)).into(t, &centre)
		return centre.Unread >= 7
	})
	var hist struct{ Samples []map[string]any }
	a.expect(200, a.do("GET", "/api/v1/system/smart/history?disk=scsi-0QEMU_QEMU_HARDDISK_drive-scsi3", nil)).into(t, &hist)
	if len(hist.Samples) != 3 { // 1 and 2 November, 2 December
		t.Fatalf("SMART history: %d", len(hist.Samples))
	}
	if r := a.do("GET", "/api/v1/system/smart/history?disk=../x", nil); r.status != 400 {
		t.Fatalf("bad disk: %d", r.status)
	}
	a.expect(200, a.do("GET", "/api/v1/system/sensors", nil))
}

func TestDriftUPSSpindown(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	var mu sync.Mutex
	drifted := true
	e.agent.SetHandler("smb.config.apply", func(p json.RawMessage) (any, error) {
		var in struct{ Check bool }
		_ = json.Unmarshal(p, &in)
		mu.Lock()
		defer mu.Unlock()
		if !in.Check {
			drifted = false
			return map[string]any{"shares": 0, "reloaded": true}, nil
		}
		changed := []string{}
		if drifted {
			changed = append(changed, "/etc/samba/smb.conf")
		}
		return map[string]any{"shares": 0, "reloaded": false, "changed": changed}, nil
	})
	var d struct {
		Files     []string
		CheckedAt int64 `json:"checked_at"`
	}
	for i := 0; i < 2; i++ {
		a.expect(200, a.do("POST", "/api/v1/system/drift/check", nil)).into(t, &d)
	}
	if strings.Join(d.Files, ",") != "/etc/samba/smb.conf" || e.countEvents("system.drift.detected") != 1 {
		t.Fatalf("drift: %+v, %d events", d, e.countEvents("system.drift.detected"))
	}

	// UPS
	for _, bad := range []map[string]any{{"mode": "standalone", "driver": "evil"}, {"mode": "netclient", "host": "10.0.0.9", "ups": "ups", "user": "mon"},
		{"mode": "netclient", "host": "a b", "ups": "ups", "user": "mon", "password": "x"}, {"mode": "on"}} {
		if r := a.do("PUT", "/api/v1/system/ups", bad); r.status != 400 {
			t.Fatalf("%v: %d", bad, r.status)
		}
	}
	a.expect(200, a.do("PUT", "/api/v1/system/ups", map[string]any{"mode": "netclient", "host": "10.0.0.9", "ups": "ups", "user": "monuser", "password": "ups-secret-pw"}))
	if !strings.Contains(lastParams(t, e, "sys.nut.apply"), "ups-secret-pw") {
		t.Fatal("the UPS password did not reach the host")
	}
	r := a.expect(200, a.do("GET", "/api/v1/system/ups", nil))
	var kv string
	_ = e.db.QueryRow(`SELECT group_concat(value, '|') FROM system_kv`).Scan(&kv)
	if strings.Contains(string(r.body), "ups-secret-pw") || strings.Contains(kv, "ups-secret-pw") || !strings.Contains(string(r.body), `"has_password":true`) {
		t.Fatalf("UPS password shown or stored in clear: %s", r.body)
	}
	a.expect(200, a.do("PUT", "/api/v1/system/ups", map[string]any{"mode": "netclient", "host": "10.0.0.9", "ups": "ups", "user": "monuser"}))
	if !strings.Contains(lastParams(t, e, "sys.nut.apply"), "ups-secret-pw") {
		t.Fatal("the stored UPS password was not kept")
	}
	a.expect(200, a.do("GET", "/api/v1/system/ups/status", nil))

	// Spindown
	if r := a.do("PUT", "/api/v1/system/spindown", map[string]any{"disks": []any{map[string]any{"disk": "../sda", "minutes": 20}}}); r.status != 400 {
		t.Fatalf("bad disk: %d", r.status)
	}
	if r := a.do("PUT", "/api/v1/system/spindown", map[string]any{"disks": []any{map[string]any{"disk": "ata-DISK1", "minutes": 331}}}); r.status != 400 {
		t.Fatalf("bad minutes: %d", r.status)
	}
	a.expect(200, a.do("PUT", "/api/v1/system/spindown", map[string]any{"disks": []any{map[string]any{"disk": "ata-DISK1", "minutes": 20}}}))
	var sd struct{ Disks []struct{ Minutes int } }
	a.expect(200, a.do("GET", "/api/v1/system/spindown", nil)).into(t, &sd)
	if len(sd.Disks) != 1 || sd.Disks[0].Minutes != 20 {
		t.Fatalf("spindown: %+v", sd)
	}
	if r := e.viewer().do("PUT", "/api/v1/system/spindown", map[string]any{"disks": []any{}}); r.status != 403 {
		t.Fatalf("a user changed the spindown: %d", r.status)
	}

	// One click re-applies everything and the drift is gone; the next checks cover NUT and spindown too.
	before := len(callsOf(e, "sys.nut.apply"))
	a.expect(204, a.do("POST", "/api/v1/system/reapply", nil))
	a.expect(200, a.do("GET", "/api/v1/system/drift", nil)).into(t, &d)
	if len(d.Files) != 0 || len(callsOf(e, "sys.nut.apply")) < before+2 {
		t.Fatalf("after re-apply: %+v", d)
	}
	if !strings.Contains(lastParams(t, e, "zfs.disk.spindown.apply"), `"check":true`) || !strings.Contains(lastParams(t, e, "sys.nut.apply"), `"check":true`) {
		t.Fatal("the drift check skipped NUT or spindown")
	}
}

func TestProtectionBundleLogsUpdate(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	ctx := context.Background()
	type prot struct {
		Items []struct {
			ID   string
			Done bool
		}
	}
	state := func() map[string]bool {
		var p prot
		a.expect(200, a.do("GET", "/api/v1/system/protection", nil)).into(t, &p)
		out := map[string]bool{}
		for _, it := range p.Items {
			out[it.ID] = it.Done
		}
		return out
	}
	s := state()
	if !s["redundancy:testpool"] || !s["second_factor"] || s["ups"] || s["restore"] || s["cloud_copy"] {
		t.Fatalf("protection: %v", s)
	}
	if err := system.MarkRestored(ctx, e.db, time.Now(), "backup.anb"); err != nil {
		t.Fatal(err)
	}
	if !state()["restore"] {
		t.Fatal("the restore is not counted")
	}

	// Secrets around, none of them may reach the support bundle.
	a.expect(201, a.do("POST", "/api/v1/notifications/channels", map[string]any{"id": "hook", "type": "webhook", "label": "Hook",
		"secret": "bundle-hmac-secret", "config": map[string]any{"url": "http://127.0.0.1:9/hook"}}))
	a.expect(200, a.do("PUT", "/api/v1/system/ups", map[string]any{"mode": "netclient", "host": "10.0.0.9", "ups": "ups", "user": "monuser", "password": "bundle-ups-pw"}))
	e.clock.Advance(auth.FreshFor + time.Second) // the sign-in no longer counts as a confirmation
	if r := a.do("GET", "/api/v1/system/support-bundle", nil); r.status != 403 || r.code() != "confirmation_required" {
		t.Fatalf("bundle without confirmation: %d", r.status)
	}
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	a.expect(200, a.do("POST", "/api/v1/auth/confirm", map[string]string{"code": code}))
	a.expect(204, a.do("PUT", "/api/v1/cloudsync/backup/passphrase", map[string]any{"passphrase": "bundle-backup-passphrase"}))
	r := a.do("GET", "/api/v1/system/support-bundle", nil)
	a.expect(200, r)
	gz, err := gzip.NewReader(bytes.NewReader(r.body))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		files[strings.TrimPrefix(h.Name, "ananas-support/")] = string(data)
	}
	for _, want := range []string{"versions.json", "events.json", "jobs.json", "models.json", "module-settings.json", "logs/audit.json", "host/zfs.pool.status.json"} {
		if _, ok := files[want]; !ok {
			t.Fatalf("bundle lacks %s: %v", want, files)
		}
	}
	for name, data := range files {
		for _, secret := range []string{"bundle-hmac-secret", "bundle-ups-pw", "bundle-backup-passphrase", password, e.secret, a.csrf, "127.0.0.1:9/hook"} {
			if strings.Contains(data, secret) {
				t.Fatalf("%s holds a secret", name)
			}
		}
	}

	// About: any reader sees the versions, the licence, the source and the notices.
	var about struct {
		Version, Licence string
		SourceURL        string `json:"source_url"`
		Affiliation      string
	}
	v := e.viewer()
	v.expect(200, v.do("GET", "/api/v1/system/about", nil)).into(t, &about)
	if about.Licence != "AGPL-3.0-only" || about.SourceURL == "" || !strings.Contains(about.Affiliation, "not affiliated") || about.Version == "" {
		t.Fatalf("about: %+v", about)
	}
	if nt := v.expect(200, v.do("GET", "/api/v1/system/notices", nil)); !strings.HasPrefix(string(nt.body), "THIRD-PARTY NOTICES") {
		t.Fatalf("notices: %.40s", nt.body)
	}
	// Logs
	var logs struct {
		Entries []struct{ Type, Message, Severity string }
	}
	a.expect(200, a.do("GET", "/api/v1/logs/events?q=SUPPORT+bundle&type=system.", nil)).into(t, &logs)
	if len(logs.Entries) != 1 || logs.Entries[0].Type != "system.support_bundle" {
		t.Fatalf("events filter: %+v", logs)
	}
	a.expect(200, a.do("GET", "/api/v1/logs/events?severity=error", nil)).into(t, &logs)
	if len(logs.Entries) != 0 {
		t.Fatalf("severity filter: %+v", logs)
	}
	c := a.expect(200, a.do("GET", "/api/v1/logs/events?format=csv&limit=5", nil))
	if !strings.HasPrefix(string(c.body), "time,severity,type,actor,unit,message,data\n") {
		t.Fatalf("csv: %s", c.body)
	}
	n := a.expect(200, a.do("GET", "/api/v1/logs/events?format=ndjson", nil))
	if strings.Count(string(n.body), "\n") < 3 {
		t.Fatalf("ndjson: %s", n.body)
	}
	a.expect(200, a.do("GET", "/api/v1/logs/smbd?q=started", nil)).into(t, &logs)
	if len(logs.Entries) != 1 || logs.Entries[0].Message != "smbd started" {
		t.Fatalf("smbd: %+v", logs)
	}
	for _, bad := range []string{"/api/v1/logs/passwd", "/api/v1/logs/events?limit=0", "/api/v1/logs/events?since=x", "/api/v1/logs/events?format=xml"} {
		if r := a.do("GET", bad, nil); r.status != 400 {
			t.Fatalf("%s: %d", bad, r.status)
		}
	}
	if r := v.do("GET", "/api/v1/logs/events", nil); r.status != 403 {
		t.Fatalf("a user read the logs: %d", r.status)
	}

	// Settings and the update notice, against a stand-in release server.
	rel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"version":"0.11.0","url":"https://example.com/release","notes":"Faster."}`)
	}))
	defer rel.Close()
	var st map[string]any
	a.expect(200, a.do("GET", "/api/v1/modules/system/settings", nil)).into(t, &st)
	st["release_url"] = rel.URL
	a.expect(200, a.do("PUT", "/api/v1/modules/system/settings", st))
	st["task_hour"] = 24
	if r := a.do("PUT", "/api/v1/modules/system/settings", st); r.status != 400 {
		t.Fatalf("bad settings: %d", r.status)
	}
	if r := a.do("PUT", "/api/v1/modules/logs/settings", map[string]any{"retention_days": 1}); r.status != 400 {
		t.Fatalf("bad retention: %d", r.status)
	}
	a.expect(200, a.do("PUT", "/api/v1/modules/logs/settings", map[string]any{"retention_days": 30}))
	if r := a.do("GET", "/api/v1/modules/nosuch/settings", nil); r.status != 404 {
		t.Fatalf("unknown module: %d", r.status)
	}
	e.system.Now = func() time.Time { return time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC) }
	e.system.Tick(ctx)
	var up struct {
		Latest    string
		Available bool
	}
	a.expect(200, a.do("GET", "/api/v1/system/update", nil)).into(t, &up)
	if !up.Available || up.Latest != "0.11.0" || e.countEvents("system.update.available") != 1 {
		t.Fatalf("update: %+v", up)
	}
}

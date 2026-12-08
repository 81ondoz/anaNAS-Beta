// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/api"
)

func TestPreferences(t *testing.T) {
	e := newEnv(t, nil)
	a, v := e.admin(), e.viewer()

	get := func(c *client) string {
		var out struct {
			Preferences json.RawMessage `json:"preferences"`
		}
		c.expect(200, c.do("GET", "/api/v1/me/preferences", nil)).into(t, &out)
		return string(out.Preferences)
	}
	if got := get(a); got != "{}" {
		t.Fatalf("fresh preferences: %s", got)
	}
	a.expect(204, a.do("PUT", "/api/v1/me/preferences", []byte(`{"preferences":{"theme":"dark","windows":[{"app":"dashboard"}]}}`)))
	a.expect(204, a.do("PUT", "/api/v1/me/preferences", []byte(`{"preferences":{"theme":"light"}}`)))
	if got := get(a); got != `{"theme":"light"}` {
		t.Fatalf("stored preferences: %s", got)
	}
	// A read-only user keeps their own, separate preferences.
	v.expect(204, v.do("PUT", "/api/v1/me/preferences", []byte(`{"preferences":{"language":"it"}}`)))
	if get(v) != `{"language":"it"}` || get(a) != `{"theme":"light"}` {
		t.Fatal("preferences are not per user")
	}

	for name, body := range map[string]string{
		"array":     `{"preferences":[1,2]}`,
		"string":    `{"preferences":"x"}`,
		"null":      `{"preferences":null}`,
		"missing":   `{}`,
		"too large": `{"preferences":{"x":"` + strings.Repeat("a", 70<<10) + `"}}`,
	} {
		if r := a.do("PUT", "/api/v1/me/preferences", []byte(body)); r.status != 400 || r.code() != "invalid_params" {
			t.Errorf("%s: HTTP %d %s", name, r.status, r.body)
		}
	}
	if r := a.do("PUT", "/api/v1/me/preferences", []byte(`{"preferences":{}}`), api.CSRFHeader, ""); r.status != 403 || r.code() != "csrf" {
		t.Errorf("without CSRF token: HTTP %d %s", r.status, r.body)
	}
	if r := e.newClient().do("GET", "/api/v1/me/preferences", nil); r.status != 401 {
		t.Errorf("without session: HTTP %d", r.status)
	}
	if get(a) != `{"theme":"light"}` {
		t.Fatal("a refused request changed the preferences")
	}
}

func TestStaticFrontend(t *testing.T) {
	e := newEnv(t, nil)
	c := e.newClient() // the interface itself needs no session

	for _, p := range []string{"/", "/ui-kit", "/some/deep/route", "/assets", "/favicon.svg/x"} {
		r := c.expect(200, c.do("GET", p, nil))
		if !bytes.Contains(r.body, []byte("<title>anaNAS</title>")) {
			t.Errorf("%s: not the interface: %s", p, r.body)
		}
		csp := r.header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "script-src") {
			t.Errorf("%s: Content-Security-Policy %q", p, csp)
		}
		if r.header.Get("Cache-Control") != "no-cache" || r.header.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: headers %v", p, r.header)
		}
	}
	// Paths that try to leave the frontend are refused by net/http or answered with the interface.
	for _, p := range []string{"/../../etc/passwd", "/%2e%2e/%2e%2e/etc/passwd", "/assets/../../go.mod"} {
		if r := c.do("GET", p, nil); r.status != 400 && !bytes.Contains(r.body, []byte("<title>anaNAS</title>")) {
			t.Errorf("%s: HTTP %d %s", p, r.status, r.body)
		}
	}
	r := c.expect(200, c.do("GET", "/assets/app.js", nil))
	if !strings.Contains(r.header.Get("Cache-Control"), "immutable") || !strings.Contains(r.header.Get("Content-Type"), "javascript") {
		t.Errorf("asset headers: %v", r.header)
	}
	c.expect(200, c.do("GET", "/favicon.svg", nil))
	if r := c.do("GET", "/assets/missing.js", nil); r.status != 404 || r.code() != "not_found" {
		t.Errorf("missing asset: HTTP %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/", nil); r.status != 404 {
		t.Errorf("POST /: HTTP %d", r.status)
	}
	// The API never falls back to the interface, and keeps its own headers.
	r = c.do("GET", "/api/v1/nope", nil)
	if r.status != 404 || r.code() != "not_found" || r.header.Get("Cache-Control") != "no-store" ||
		!strings.HasPrefix(r.header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("unknown API route: HTTP %d %v %s", r.status, r.header, r.body)
	}
	r = c.expect(200, c.do("GET", "/api/v1/health", nil))
	if r.header.Get("Cache-Control") != "no-store" {
		t.Errorf("API Cache-Control: %q", r.header.Get("Cache-Control"))
	}
}

// A text file of the frontend is sent in the best precompressed variant the client accepts, with the type of the
// file itself, the caching of the file itself and "Vary: Accept-Encoding"; a variant is never served by its name.
func TestStaticPrecompressed(t *testing.T) {
	e := newEnv(t, nil)
	c := e.newClient()
	gunzip := func(b []byte) string {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return "not gzip: " + err.Error()
		}
		out, _ := io.ReadAll(zr)
		return string(out)
	}
	for _, tc := range []struct {
		accept, coding, body string
	}{
		{"gzip, deflate, br, zstd", "br", "br of app.js"},
		{"br", "br", "br of app.js"},
		{"BR;q=0.1", "br", "br of app.js"},
		{"gzip", "gzip", testScript},
		{"gzip;q=1.0, br;q=0", "gzip", testScript},
		{"br ; q = 0 , gzip ; q = 0.5", "gzip", testScript},
		{"identity", "", testScript},
		{"br;q=0, gzip;q=0", "", testScript},
		{"br;q=x", "", testScript},
		{"brotli, x-gzip, *", "", testScript},
		{"deflate", "", testScript},
	} {
		r := c.expect(200, c.do("GET", "/assets/app.js", nil, "Accept-Encoding", tc.accept))
		got := string(r.body)
		if tc.coding == "gzip" {
			got = gunzip(r.body)
		}
		if r.header.Get("Content-Encoding") != tc.coding || got != tc.body {
			t.Errorf("Accept-Encoding %q: Content-Encoding %q, body %q", tc.accept, r.header.Get("Content-Encoding"), got)
		}
		if r.header.Get("Vary") != "Accept-Encoding" || !strings.Contains(r.header.Get("Content-Type"), "javascript") ||
			!strings.Contains(r.header.Get("Cache-Control"), "immutable") || r.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("Accept-Encoding %q: headers %v", tc.accept, r.header)
		}
	}
	// HEAD: the headers of the variant, its length, no body.
	r := c.expect(200, c.do("HEAD", "/assets/app.js", nil, "Accept-Encoding", "br"))
	if r.header.Get("Content-Encoding") != "br" || r.header.Get("Content-Length") != strconv.Itoa(len("br of app.js")) || len(r.body) != 0 {
		t.Errorf("HEAD: %v, %d bytes", r.header, len(r.body))
	}
	// A variant is sent whole (a range of compressed bytes is of no use); the file itself still answers ranges.
	r = c.expect(200, c.do("GET", "/assets/app.js", nil, "Accept-Encoding", "br", "Range", "bytes=0-1"))
	if string(r.body) != "br of app.js" || r.header.Get("Content-Encoding") != "br" || r.header.Get("Accept-Ranges") != "" {
		t.Errorf("range of a variant: %q %v", r.body, r.header)
	}
	r = c.expect(206, c.do("GET", "/assets/app.js", nil, "Accept-Encoding", "identity", "Range", "bytes=0-6"))
	if string(r.body) != "console" || r.header.Get("Content-Encoding") != "" {
		t.Errorf("range of the file: %q %v", r.body, r.header)
	}
	// The page, and every route that falls back to it.
	for _, p := range []string{"/", "/some/deep/route"} {
		r = c.expect(200, c.do("GET", p, nil, "Accept-Encoding", "br, gzip"))
		if string(r.body) != "br of index.html" || r.header.Get("Content-Encoding") != "br" || r.header.Get("Vary") != "Accept-Encoding" ||
			!strings.HasPrefix(r.header.Get("Content-Type"), "text/html") || r.header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: %q %v", p, r.body, r.header)
		}
	}
	// A file without variants is sent as it is and does not vary.
	r = c.expect(200, c.do("GET", "/favicon.svg", nil, "Accept-Encoding", "br, gzip"))
	if string(r.body) != "<svg/>" || r.header.Get("Content-Encoding") != "" || r.header.Get("Vary") != "" {
		t.Errorf("icon: %q %v", r.body, r.header)
	}
	// A variant has no address of its own: under assets/ it is missing, elsewhere the page answers.
	for _, p := range []string{"/assets/app.js.br", "/assets/app.js.gz"} {
		if r := c.do("GET", p, nil); r.status != 404 || r.code() != "not_found" {
			t.Errorf("%s: HTTP %d %s", p, r.status, r.body)
		}
	}
	for _, p := range []string{"/index.html.br", "/index.html.gz"} {
		r = c.expect(200, c.do("GET", p, nil, "Accept-Encoding", "identity"))
		if string(r.body) != testIndex || r.header.Get("Content-Encoding") != "" {
			t.Errorf("%s: %q %v", p, r.body, r.header)
		}
	}
}

func TestMetricsHistory(t *testing.T) {
	e := newEnv(t, nil)
	v := e.viewer()
	var out struct {
		Samples []struct {
			Time    string
			Network []struct{ Interface string }
		}
	}
	v.expect(200, v.do("GET", "/api/v1/metrics/history", nil)).into(t, &out)
	if len(out.Samples) != 0 {
		t.Fatalf("history before anybody watched: %d samples", len(out.Samples))
	}
	conn, _, err := v.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readWS(t, conn) // hello
	writeWS(t, conn, `{"type":"subscribe","topics":["metrics"]}`)
	for n := 0; n < 3; {
		if readWS(t, conn).Type == "metrics.sample" {
			n++
		}
	}
	v.expect(200, v.do("GET", "/api/v1/metrics/history", nil)).into(t, &out)
	if len(out.Samples) < 3 || len(out.Samples) > 300 {
		t.Fatalf("%d samples in the history", len(out.Samples))
	}
	if s := out.Samples[0]; s.Time == "" || len(s.Network) != 1 || s.Network[0].Interface != "vmbr0" {
		t.Fatalf("history sample not filtered: %+v", s)
	}
}

func TestPoolCapacityHistory(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	ctx := context.Background()
	day := time.Now().UTC()
	// Two samples on the same day leave one row; an old one falls out of the requested range.
	for _, when := range []time.Time{day, day, day.AddDate(0, 0, -40)} {
		if err := api.SampleCapacity(ctx, e.db, e.ac, when); err != nil {
			t.Fatal(err)
		}
	}
	var out struct {
		Samples []struct {
			Pool      string
			Day       string
			Size      int64 `json:"size_bytes"`
			Allocated int64 `json:"allocated_bytes"`
		}
	}
	a.expect(200, a.do("GET", "/api/v1/storage/pools/history", nil)).into(t, &out)
	if len(out.Samples) != 2 || out.Samples[0].Day >= out.Samples[1].Day {
		t.Fatalf("90 days: %+v", out.Samples)
	}
	if s := out.Samples[1]; s.Pool != "testpool" || s.Day != day.Format(time.DateOnly) || s.Size != 8053063680 || s.Allocated != 1048576 {
		t.Fatalf("sample: %+v", s)
	}
	a.expect(200, a.do("GET", "/api/v1/storage/pools/history?days=7", nil)).into(t, &out)
	if len(out.Samples) != 1 {
		t.Fatalf("7 days: %+v", out.Samples)
	}
	// A hostile or absurd range is clamped, not passed on.
	a.expect(200, a.do("GET", "/api/v1/storage/pools/history?days=-5%3BDROP", nil))
	a.expect(200, a.do("GET", "/api/v1/storage/pools/history?days=999999999", nil))

	// When the agent fails nothing is stored and the error is returned.
	e.agent.SetError("zfs.pool.status", "internal", "boom")
	if err := api.SampleCapacity(ctx, e.db, e.ac, day.AddDate(0, 0, 1)); err == nil {
		t.Fatal("no error from a failing agent")
	}
}

func TestDiskListIsCached(t *testing.T) {
	diskCache = time.Minute
	defer func() { diskCache = 0 }()
	e := newEnv(t, nil)
	a := e.admin()
	smartCalls := func() (n int) {
		for _, r := range e.pve.Requests() {
			if strings.Contains(r, "/disks/smart") {
				n++
			}
		}
		return n
	}
	first := a.expect(200, a.do("GET", "/api/v1/storage/disks", nil))
	n := smartCalls()
	if n == 0 {
		t.Fatal("SMART was not asked")
	}
	second := a.expect(200, a.do("GET", "/api/v1/storage/disks", nil))
	if smartCalls() != n || !bytes.Equal(first.body, second.body) {
		t.Fatalf("the second call asked SMART again (%d → %d)", n, smartCalls())
	}
}

// TestDevServer is the development mode of the backend: the whole service, with the simulated agent and
// Proxmox API and the built frontend, on a fixed address until interrupted. Playwright starts it; by hand:
//
//	ANANAS_DEV_LISTEN=127.0.0.1:8443 go test ./server/internal/api -run TestDevServer -count=1 -timeout 0
//
// The setup token of the first run is "test-setup-token".
func TestDevServer(t *testing.T) {
	addr := os.Getenv("ANANAS_DEV_LISTEN")
	if addr == "" {
		t.Skip("set ANANAS_DEV_LISTEN to run the development server")
	}
	devListen = addr
	defer func() { devListen = "" }()
	e := newEnv(t, nil)
	e.agent.SampleEvery = time.Second
	installDevZFS(e.agent)
	installDevFS(e.agent)
	installDevCloud(e.agent)
	installDevIOS(e.agent)
	// One connected SMB user, so the Dashboard widget and the Sessions tab have something to show.
	e.agent.SetResult("smb.sessions.list", map[string]any{"sessions": []map[string]any{{
		"session_id": "3241", "pid": 4242, "user": "alice", "machine": "192.168.10.50", "address": "192.168.10.50",
		"dialect": "SMB3_11", "encrypted": false, "signed": true,
		"connected_at": time.Now().Add(-25 * time.Minute).UTC().Format(time.RFC3339), "shares": []string{"Docs"},
	}}})

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	fmt.Printf("development server on https://%s (setup token: %s)\n", addr, setupToken)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for i := 0; ; i++ { // samples that move, so the charts have something to draw
		select {
		case <-stop:
			return
		case now := <-tick.C:
			wave := float64(i%20) / 20
			e.agent.SetResult("sys.metrics.stream", map[string]any{
				"time": now.UTC().Format(time.RFC3339), "interval_ms": 1000,
				"cpu":  map[string]any{"usage_percent": 10 + 40*wave, "iowait_percent": 1},
				"load": []float64{0.5 + wave, 0.4, 0.3},
				"memory": map[string]any{"total_bytes": 8 << 30, "available_bytes": int64((4 - wave) * (1 << 30)),
					"swap_total_bytes": 0, "swap_free_bytes": 0, "arc_bytes": 1 << 30},
				"network": []map[string]any{{"interface": "vmbr0", "rx_bytes": 1000 * i, "tx_bytes": 2000 * i,
					"rx_bytes_per_sec": 4e6 * wave, "tx_bytes_per_sec": 1e6 * (1 - wave)}},
				"pools": []map[string]any{{"name": "testpool", "read_bytes": 100 * i, "written_bytes": 200 * i,
					"read_ops": i, "write_ops": 2 * i, "read_bytes_per_sec": 2e7 * wave, "written_bytes_per_sec": 5e6,
					"read_ops_per_sec": 50 * wave, "write_ops_per_sec": 12}},
			})
		}
	}
}

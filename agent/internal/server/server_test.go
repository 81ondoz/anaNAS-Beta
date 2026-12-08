// SPDX-License-Identifier: AGPL-3.0-only

package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/config"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/testcerts"
	"github.com/81ondoz/ananas/agent/proto"
)

type fixture struct {
	t     *testing.T
	ca    *testcerts.CA
	url   string
	audit *audit.Memory
}

// newFixture starts a real mutual-TLS server on the loopback interface with two stub operations registered
// under real contract names, so schema validation is the production one.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ca := testcerts.NewCA(t, "anaNAS test CA")
	caFile, certFile, keyFile := ca.WriteServerFiles(t.TempDir(), 24*time.Hour)
	tlsConfig, err := TLSConfig(config.TLS{CAFile: caFile, CertFile: certFile, KeyFile: keyFile})
	if err != nil {
		t.Fatal(err)
	}

	mem := &audit.Memory{}
	reg := registry.New(mem)
	err = reg.Register(
		registry.Op{Name: "zfs.snapshot.list", Handler: func(_ context.Context, p json.RawMessage) (any, error) {
			if strings.Contains(string(p), "testpool/gone") {
				return nil, apierr.New(apierr.NotFound, "pool or dataset does not exist")
			}
			return map[string]any{"snapshots": []any{}}, nil
		}},
		registry.Op{Name: "sys.metrics.stream", Stream: func(_ context.Context, p json.RawMessage, emit func(any) error) error {
			if err := emit(map[string]int{"n": 1}); err != nil {
				return err
			}
			if strings.Contains(string(p), "60000") {
				return apierr.New(apierr.Internal, "boom")
			}
			return emit(map[string]int{"n": 2})
		}},
	)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(reg, []string{"ananas-api"}, "9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.TLS = tlsConfig
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return &fixture{t: t, ca: ca, url: ts.URL, audit: mem}
}

func (f *fixture) client(certs ...tls.Certificate) *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: f.ca.Pool(), Certificates: certs, MinVersion: tls.VersionTLS13,
		}},
	}
}

func (f *fixture) api() *http.Client { return f.client(f.ca.Client("ananas-api")) }

func (f *fixture) post(c *http.Client, op, body string) (*http.Response, envelopeIn) {
	f.t.Helper()
	resp, err := c.Post(f.url+"/v1/op/"+op, "application/json", strings.NewReader(body))
	if err != nil {
		f.t.Fatalf("POST %s: %v", op, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env envelopeIn
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		schema, err := proto.Document("response.schema.json")
		if err != nil {
			f.t.Fatal(err)
		}
		if err := proto.Validate(schema, raw); err != nil {
			f.t.Fatalf("response does not match the contract: %v\n%s", err, raw)
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			f.t.Fatal(err)
		}
	}
	env.raw = string(raw)
	return resp, env
}

type envelopeIn struct {
	OK        bool            `json:"ok"`
	RequestID string          `json:"request_id"`
	Result    json.RawMessage `json:"result"`
	Error     *apierr.Error   `json:"error"`
	raw       string
}

func TestOperationRoundTrip(t *testing.T) {
	f := newFixture(t)
	resp, env := f.post(f.api(), "zfs.snapshot.list",
		`{"request_id":"req-42","user":"admin@ananas","params":{"dataset":"testpool/nas"}}`)
	if resp.StatusCode != 200 || !env.OK || env.RequestID != "req-42" || string(env.Result) != `{"snapshots":[]}` {
		t.Fatalf("status %d, envelope %s", resp.StatusCode, env.raw)
	}
	entries := f.audit.Entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.RequestID != "req-42" || e.User != "admin@ananas" || e.Client != "ananas-api" || e.Op != "zfs.snapshot.list" ||
		!e.OK || string(e.Params) != `{"dataset":"testpool/nas"}` || e.Remote == "" {
		t.Errorf("unexpected audit entry: %+v", e)
	}
}

func TestClientWithoutCertificateIsRefused(t *testing.T) {
	f := newFixture(t)
	_, err := f.client().Post(f.url+"/v1/op/zfs.snapshot.list", "application/json", strings.NewReader(`{}`))
	if err == nil {
		t.Fatal("a client without a certificate completed a request")
	}
	if _, err := f.client().Get(f.url + "/v1/version"); err == nil {
		t.Fatal("a client without a certificate read the version")
	}
	if n := len(f.audit.Entries()); n != 0 {
		t.Errorf("audit entries = %d, want 0", n)
	}
}

func TestClientFromAnotherCAIsRefused(t *testing.T) {
	f := newFixture(t)
	other := testcerts.NewCA(t, "Someone else")
	_, err := f.client(other.Client("ananas-api")).Get(f.url + "/v1/version")
	if err == nil {
		t.Fatal("a certificate signed by another CA was accepted")
	}
}

func TestClientWithUnlistedNameIsForbidden(t *testing.T) {
	f := newFixture(t)
	c := f.client(f.ca.Client("ananas-backup"))
	resp, env := f.post(c, "zfs.snapshot.list", `{"request_id":"r1","user":"u","params":{"dataset":"testpool"}}`)
	if resp.StatusCode != http.StatusForbidden || env.Error == nil || env.Error.Code != apierr.Forbidden {
		t.Fatalf("status %d, envelope %s", resp.StatusCode, env.raw)
	}
	resp2, err := c.Get(f.url + "/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Errorf("version status = %d, want 403", resp2.StatusCode)
	}
}

func TestOldTLSVersionIsRefused(t *testing.T) {
	f := newFixture(t)
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: f.ca.Pool(), Certificates: []tls.Certificate{f.ca.Client("ananas-api")}, MaxVersion: tls.VersionTLS12,
	}}}
	if _, err := c.Get(f.url + "/v1/version"); err == nil {
		t.Fatal("a TLS 1.2 handshake was accepted")
	}
}

func TestVersion(t *testing.T) {
	f := newFixture(t)
	resp, err := f.api().Get(f.url + "/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil || !env.OK {
		t.Fatalf("decode: %v", err)
	}
	schema, err := proto.Document("version.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.Validate(schema, env.Result); err != nil {
		t.Fatalf("version does not match the contract: %v\n%s", err, env.Result)
	}
	var v struct {
		AgentVersion    string          `json:"agent_version"`
		ContractVersion string          `json:"contract_version"`
		Operations      []registry.Info `json:"operations"`
	}
	_ = json.Unmarshal(env.Result, &v)
	if v.AgentVersion != "9.9.9" || v.ContractVersion != proto.ContractVersion || len(v.Operations) != 2 ||
		!v.Operations[0].Stream {
		t.Errorf("unexpected version: %+v", v)
	}
}

func TestBadRequests(t *testing.T) {
	f := newFixture(t)
	c := f.api()
	cases := []struct {
		name, op, body string
		status         int
		code           string
	}{
		{"not JSON", "zfs.snapshot.list", `dataset=testpool`, 400, apierr.BadRequest},
		{"empty body", "zfs.snapshot.list", ``, 400, apierr.BadRequest},
		{"missing request_id", "zfs.snapshot.list", `{"user":"u","params":{"dataset":"testpool"}}`, 400, apierr.BadRequest},
		{"missing user", "zfs.snapshot.list", `{"request_id":"r","params":{"dataset":"testpool"}}`, 400, apierr.BadRequest},
		{"request_id with newline", "zfs.snapshot.list", `{"request_id":"r\n{\"ok\":true}","user":"u"}`, 400, apierr.BadRequest},
		{"user with shell characters", "zfs.snapshot.list", `{"request_id":"r","user":"u;id"}`, 400, apierr.BadRequest},
		{"extra envelope field", "zfs.snapshot.list", `{"request_id":"r","user":"u","sudo":true}`, 400, apierr.BadRequest},
		{"params not an object", "zfs.snapshot.list", `{"request_id":"r","user":"u","params":"testpool"}`, 400, apierr.BadRequest},
		{"schema violation", "zfs.snapshot.list", `{"request_id":"r","user":"u","params":{"dataset":"a;b"}}`, 400, apierr.InvalidParams},
		{"unknown operation", "zfs.pool.destroy", `{"request_id":"r","user":"u"}`, 404, apierr.UnknownOp},
		{"operation name with traversal", "..%2f..%2fetc%2fpasswd", `{"request_id":"r","user":"u"}`, 404, apierr.UnknownOp},
		{"operation name with shell", "sys.info;id", `{"request_id":"r","user":"u"}`, 404, apierr.UnknownOp},
		{"handler error", "zfs.snapshot.list", `{"request_id":"r","user":"u","params":{"dataset":"testpool/gone"}}`, 404, apierr.NotFound},
	}
	for _, tc := range cases {
		resp, env := f.post(c, tc.op, tc.body)
		if resp.StatusCode != tc.status || env.Error == nil || env.Error.Code != tc.code || env.OK {
			t.Errorf("%s: status %d, body %s; want %d %s", tc.name, resp.StatusCode, env.raw, tc.status, tc.code)
		}
	}
}

func TestOversizedBodyIsRefused(t *testing.T) {
	f := newFixture(t)
	body := `{"request_id":"r","user":"u","params":{"dataset":"` + strings.Repeat("a", maxBody) + `"}}`
	resp, env := f.post(f.api(), "zfs.snapshot.list", body)
	if resp.StatusCode != 400 || env.Error == nil || env.Error.Code != apierr.BadRequest {
		t.Errorf("status %d, body %.200s", resp.StatusCode, env.raw)
	}
}

func TestWrongMethodAndPath(t *testing.T) {
	f := newFixture(t)
	c := f.api()
	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/op/zfs.snapshot.list"},
		{"DELETE", "/v1/op/zfs.snapshot.list"},
		{"POST", "/v1/version"},
		{"GET", "/"},
		{"POST", "/v1/op/"},
		{"POST", "/v1/op/zfs.snapshot.list/extra"},
		{"POST", "/v2/op/zfs.snapshot.list"},
	} {
		req, _ := http.NewRequest(tc.method, f.url+tc.path, bytes.NewReader([]byte(`{"request_id":"r","user":"u"}`)))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 && resp.StatusCode != 405 {
			t.Errorf("%s %s: status %d, want 404 or 405", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func readEvents(t *testing.T, body io.Reader) []string {
	t.Helper()
	var events []string
	var event string
	sc := bufio.NewScanner(body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			events = append(events, event+" "+strings.TrimPrefix(line, "data: "))
		}
	}
	return events
}

func TestStream(t *testing.T) {
	f := newFixture(t)
	resp, err := f.api().Post(f.url+"/v1/op/sys.metrics.stream", "application/json",
		strings.NewReader(`{"request_id":"s1","user":"admin","params":{"interval_ms":500}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" || resp.Header.Get("X-Request-Id") != "s1" {
		t.Fatalf("content type %q, request id %q", ct, resp.Header.Get("X-Request-Id"))
	}
	events := readEvents(t, resp.Body)
	if len(events) != 2 || events[0] != `sample {"n":1}` || events[1] != `sample {"n":2}` {
		t.Errorf("events = %q", events)
	}
}

func TestStreamErrorAfterFirstEvent(t *testing.T) {
	f := newFixture(t)
	resp, err := f.api().Post(f.url+"/v1/op/sys.metrics.stream", "application/json",
		strings.NewReader(`{"request_id":"s2","user":"admin","params":{"interval_ms":60000}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := readEvents(t, resp.Body)
	if len(events) != 2 || events[1] != `error {"code":"internal","message":"boom"}` {
		t.Errorf("events = %q", events)
	}
}

func TestStreamRejectedBeforeStartIsPlainJSON(t *testing.T) {
	f := newFixture(t)
	resp, env := f.post(f.api(), "sys.metrics.stream", `{"request_id":"s3","user":"admin","params":{"interval_ms":1}}`)
	if resp.StatusCode != 400 || env.Error == nil || env.Error.Code != apierr.InvalidParams {
		t.Errorf("status %d, body %s", resp.StatusCode, env.raw)
	}
}

func TestTLSConfigErrors(t *testing.T) {
	dir := t.TempDir()
	ca := testcerts.NewCA(t, "CA")
	caFile, certFile, keyFile := ca.WriteServerFiles(dir, time.Hour)
	if _, err := TLSConfig(config.TLS{CAFile: caFile, CertFile: certFile, KeyFile: dir + "/missing.key"}); err == nil {
		t.Error("missing key accepted")
	}
	if _, err := TLSConfig(config.TLS{CAFile: dir + "/missing.crt", CertFile: certFile, KeyFile: keyFile}); err == nil {
		t.Error("missing CA accepted")
	}
	if _, err := TLSConfig(config.TLS{CAFile: keyFile, CertFile: certFile, KeyFile: keyFile}); err == nil {
		t.Error("CA file without a certificate accepted")
	}
	cfg, err := TLSConfig(config.TLS{CAFile: caFile, CertFile: certFile, KeyFile: keyFile})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS13 || cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Errorf("weak TLS configuration: %+v", cfg)
	}
}

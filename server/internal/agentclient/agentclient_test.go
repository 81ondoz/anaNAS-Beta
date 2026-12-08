// SPDX-License-Identifier: AGPL-3.0-only

package agentclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/agent/proto"
	"github.com/81ondoz/ananas/server/internal/agentclient"
)

func newClient(t *testing.T, a *agenttest.Agent) *agentclient.Client {
	t.Helper()
	c, err := agentclient.NewFromPEM(a.URL, a.CAPEM, a.ClientCertPEM, a.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestVersionAndCall(t *testing.T) {
	a := agenttest.Start(t)
	c := newClient(t, a)
	v, err := c.Version(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v.AgentVersion != agenttest.AgentVersion || len(v.Operations) != len(proto.OpNames()) {
		t.Fatalf("unexpected version: %+v", v)
	}
	raw, err := c.Call(context.Background(), "admin", "sys.info", nil)
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Hostname string `json:"hostname"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.Hostname != "testhost" {
		t.Fatalf("unexpected result: %s (%v)", raw, err)
	}
	calls := a.Calls()
	last := calls[len(calls)-1]
	if last.Op != "sys.info" || last.User != "admin" || last.RequestID == "" || !last.OK {
		t.Fatalf("audit record: %+v", last)
	}
}

func TestCallPassesParamsAndAgentErrors(t *testing.T) {
	a := agenttest.Start(t)
	c := newClient(t, a)
	ctx := context.Background()

	if _, err := c.Call(ctx, "admin", "zfs.pool.status", map[string]string{"pool": "testpool"}); err != nil {
		t.Fatal(err)
	}
	// Hostile names never reach a handler: the agent's schema rejects them.
	for _, name := range []string{"testpool; rm -rf /", "$(id)", "../etc", "-o", "testpool\n"} {
		_, err := c.Call(ctx, "admin", "zfs.pool.status", map[string]string{"pool": name})
		var aerr *agentclient.Error
		if !errors.As(err, &aerr) || aerr.Code != "invalid_params" || aerr.Status != 400 {
			t.Fatalf("%q: expected invalid_params, got %v", name, err)
		}
	}
	a.SetError("zfs.pool.status", "not_found", "no such pool")
	_, err := c.Call(ctx, "admin", "zfs.pool.status", nil)
	var aerr *agentclient.Error
	if !errors.As(err, &aerr) || aerr.Code != "not_found" || aerr.Status != 404 {
		t.Fatalf("expected not_found, got %v", err)
	}
}

func TestCallRejectsBadInput(t *testing.T) {
	a := agenttest.Start(t)
	c := newClient(t, a)
	ctx := context.Background()
	before := len(a.Calls())
	if _, err := c.Call(ctx, "bad user;", "sys.info", nil); !errors.Is(err, agentclient.ErrBadUser) {
		t.Fatalf("expected ErrBadUser, got %v", err)
	}
	for _, op := range []string{"../v1/version", "sys.info/../x", "SYS.INFO", "sys.unknown", ""} {
		if _, err := c.Call(ctx, "admin", op, nil); err == nil {
			t.Fatalf("operation %q accepted", op)
		}
	}
	if _, err := c.Call(ctx, "admin", "sys.metrics.stream", nil); err == nil {
		t.Fatal("stream accepted by Call")
	}
	if n := len(a.Calls()); n != before {
		t.Fatalf("%d requests reached the agent", n-before)
	}
}

func TestResultOutsideContractIsRefused(t *testing.T) {
	a := agenttest.Start(t)
	c := newClient(t, a)
	a.SetRawResult("sys.info", `{"hostname":"x","injected":true}`)
	if _, err := c.Call(context.Background(), "admin", "sys.info", nil); !errors.Is(err, agentclient.ErrContract) {
		t.Fatalf("expected ErrContract, got %v", err)
	}
}

func TestStream(t *testing.T) {
	a := agenttest.Start(t)
	c := newClient(t, a)
	n := 0
	err := c.Stream(context.Background(), "admin", "sys.metrics.stream", map[string]int{"count": 3},
		func(json.RawMessage) error { n++; return nil })
	if err != nil || n != 3 {
		t.Fatalf("got %d events, err %v", n, err)
	}

	// Cancelling the context stops an endless stream on the agent too.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- c.Stream(ctx, "admin", "sys.metrics.stream", nil, func(json.RawMessage) error {
			cancel()
			return nil
		})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not stop")
	}
	deadline := time.Now().Add(5 * time.Second)
	for a.ActiveStreams() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("agent stream still running")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A request rejected before the stream starts comes back as a normal error.
	err = c.Stream(context.Background(), "admin", "sys.metrics.stream", map[string]int{"interval_ms": 1},
		func(json.RawMessage) error { return nil })
	var aerr *agentclient.Error
	if !errors.As(err, &aerr) || aerr.Code != "invalid_params" {
		t.Fatalf("expected invalid_params, got %v", err)
	}
}

func TestCertificates(t *testing.T) {
	a := agenttest.Start(t)
	ctx := context.Background()

	// A client certificate with another common name completes the handshake but is refused.
	certPEM, keyPEM := a.IssueClient("intruder")
	c, err := agentclient.NewFromPEM(a.URL, a.CAPEM, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	var aerr *agentclient.Error
	if _, err := c.Version(ctx); !errors.As(err, &aerr) || aerr.Code != "forbidden" {
		t.Fatalf("expected forbidden, got %v", err)
	}

	// An agent whose certificate is signed by another CA is not trusted.
	other := agenttest.Start(t)
	c, err = agentclient.NewFromPEM(a.URL, other.CAPEM, a.ClientCertPEM, a.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Version(ctx); !errors.Is(err, agentclient.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable, got %v", err)
	}

	// A client certificate from another CA fails the handshake.
	c, err = agentclient.NewFromPEM(a.URL, a.CAPEM, other.ClientCertPEM, other.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Version(ctx); !errors.Is(err, agentclient.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable, got %v", err)
	}

	if _, err := agentclient.NewFromPEM("http://127.0.0.1:1", a.CAPEM, a.ClientCertPEM, a.ClientKeyPEM); err == nil {
		t.Fatal("plain http accepted")
	}
}

// SPDX-License-Identifier: AGPL-3.0-only

package agenttest

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

func post(t *testing.T, a *Agent, op, params string) (int, map[string]any) {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(a.CAPEM)
	pair, err := tls.X509KeyPair(a.ClientCertPEM, a.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{pair},
	}}}
	body := `{"request_id":"r1","user":"tester","params":` + params + `}`
	resp, err := c.Post(a.URL+"/v1/op/"+op, "application/json", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

func TestSetHandlerReplacesTheCannedResultBetweenRequests(t *testing.T) {
	a := Start(t)
	if code, out := post(t, a, "zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":"testpool/a"}`); code != 200 || out["ok"] != true {
		t.Fatalf("default: %d %v", code, out)
	}
	var mu sync.Mutex
	var got []string
	a.SetHandler("zfs.dataset.destroy", func(params json.RawMessage) (any, error) {
		var p struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(params, &p)
		mu.Lock()
		got = append(got, p.Name)
		mu.Unlock()
		return map[string]string{"dataset": p.Name}, nil
	})
	for i := 0; i < 2; i++ {
		code, out := post(t, a, "zfs.dataset.destroy", `{"name":"testpool/b","confirm_name":"testpool/b"}`)
		if code != 200 || out["result"].(map[string]any)["dataset"] != "testpool/b" {
			t.Fatalf("handler: %d %v", code, out)
		}
	}
	if len(got) != 2 {
		t.Errorf("handler called %d times, want 2", len(got))
	}
}

func TestSetHandlerErrorsAndInvalidResults(t *testing.T) {
	a := Start(t)
	a.SetHandler("zfs.dataset.destroy", func(json.RawMessage) (any, error) {
		return nil, apierr.New(apierr.Busy, "in use")
	})
	if code, out := post(t, a, "zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":"testpool/a"}`); code != 409 ||
		out["error"].(map[string]any)["code"] != apierr.Busy {
		t.Errorf("error passthrough: %d %v", code, out)
	}
	a.SetHandler("zfs.dataset.destroy", func(json.RawMessage) (any, error) { return map[string]int{"nope": 1}, nil })
	if code, out := post(t, a, "zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":"testpool/a"}`); code != 500 {
		t.Errorf("a result that breaks the contract must fail: %d %v", code, out)
	}
}

func TestSetHandlerIsSafeWhileServing(t *testing.T) {
	a := Start(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			a.SetHandler("zfs.snapshot.create", func(json.RawMessage) (any, error) {
				return map[string]string{"snapshot": "testpool@x"}, nil
			})
		}()
		go func() {
			defer wg.Done()
			post(t, a, "zfs.snapshot.create", `{"dataset":"testpool","name":"x"}`)
		}()
	}
	wg.Wait()
}

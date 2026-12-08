// SPDX-License-Identifier: AGPL-3.0-only

// Package optest holds helpers shared by the tests of the operation families. It is imported only by tests.
package optest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/proto"
)

// MaliciousNames are inputs every operation taking a pool or dataset name must reject before starting any
// command: shell metacharacters, command substitution, path traversal, option injection, control characters.
var MaliciousNames = []string{
	"testpool; rm -rf /",
	"testpool;id",
	"testpool && id",
	"testpool | cat /etc/shadow",
	"$(id)",
	"testpool/$(id)",
	"testpool/`id`",
	"${IFS}",
	"../etc",
	"testpool/../../etc",
	"testpool/..",
	"testpool/./x",
	"/testpool",
	"testpool/",
	"testpool//x",
	"-o",
	"--help",
	"testpool/-r",
	"testpool@snap",
	"testpool/nas@snap",
	"testpool#bookmark",
	"testpool/a b",
	"testpool\n/etc",
	"testpool\x00",
	"testpool/%s",
	"testpool/*",
	"testpool/'x'",
	"testpool/\"x\"",
	"testpool\\x",
	"",
}

// Harness is a registry with the given operations and an in-memory audit log.
type Harness struct {
	T     *testing.T
	Reg   *registry.Registry
	Audit *audit.Memory
}

// New registers ops in a fresh registry.
func New(t *testing.T, ops []registry.Op) *Harness {
	t.Helper()
	mem := &audit.Memory{}
	reg := registry.New(mem)
	if err := reg.Register(ops...); err != nil {
		t.Fatalf("register: %v", err)
	}
	return &Harness{T: t, Reg: reg, Audit: mem}
}

func request(params string) registry.Request {
	return registry.Request{ID: "test-1", User: "tester", Client: "ananas-api", Params: json.RawMessage(params)}
}

// Call invokes an operation through the registry (so schema validation applies), requires success, checks the
// result against the result schema of the contract and decodes it into out when out is not nil.
func (h *Harness) Call(name, params string, out any) []byte {
	h.T.Helper()
	result, aerr := h.Reg.Invoke(context.Background(), name, request(params))
	if aerr != nil {
		h.T.Fatalf("%s %s: unexpected error: %v", name, params, aerr)
	}
	return h.checkResult(name, result, out)
}

func (h *Harness) checkResult(name string, result, out any) []byte {
	h.T.Helper()
	data, err := json.Marshal(result)
	if err != nil {
		h.T.Fatalf("%s: marshal result: %v", name, err)
	}
	schema, _ := h.Reg.ResultSchema(name)
	if err := proto.Validate(schema, data); err != nil {
		h.T.Fatalf("%s: result does not match the contract: %v\n%s", name, err, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			h.T.Fatalf("%s: decode result: %v", name, err)
		}
	}
	return data
}

// Fail invokes an operation and requires it to fail with one of the given error codes.
func (h *Harness) Fail(name, params string, codes ...string) *apierr.Error {
	h.T.Helper()
	_, aerr := h.Reg.Invoke(context.Background(), name, request(params))
	if aerr == nil {
		h.T.Fatalf("%s %s: accepted, expected one of %v", name, params, codes)
	}
	for _, c := range codes {
		if aerr.Code == c {
			return aerr
		}
	}
	h.T.Fatalf("%s %s: failed with %q (%s), expected one of %v", name, params, aerr.Code, aerr.Message, codes)
	return nil
}

// Stream invokes a streaming operation, validates every event against the contract and returns them as JSON.
func (h *Harness) Stream(ctx context.Context, name, params string) ([][]byte, *apierr.Error) {
	h.T.Helper()
	var events [][]byte
	aerr := h.Reg.InvokeStream(ctx, name, request(params), func(v any) error {
		events = append(events, h.checkResult(name, v, nil))
		return nil
	})
	return events, aerr
}

// JSONString encodes s as a JSON string literal, for building parameter documents from hostile input.
func JSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// MaliciousSnapshots are hostile full snapshot names (dataset@snap), to be rejected before any command starts.
var MaliciousSnapshots = []string{
	"testpool/a@",
	"@x",
	"testpool/a@b@c",
	"testpool/a@../x",
	"testpool/a@-r",
	"testpool/a@b c",
	"testpool/a@b;id",
	"testpool/a@$(id)",
	"testpool/a@b/c",
	"testpool/a@x\x00",
	"testpool/a@x\n",
	"testpool/a#bm",
	"testpool/a",
	"",
}

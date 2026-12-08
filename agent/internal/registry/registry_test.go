// SPDX-License-Identifier: AGPL-3.0-only

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/audit"
)

func okHandler(calls *int) Handler {
	return func(context.Context, json.RawMessage) (any, error) {
		*calls++
		return map[string]any{"snapshots": []any{}}, nil
	}
}

func req(params string) Request {
	return Request{ID: "r1", User: "admin", Client: "ananas-api", Params: json.RawMessage(params)}
}

func TestRegisterRejectsOperationsOutsideTheContract(t *testing.T) {
	n := 0
	for name, op := range map[string]Op{
		"no schema":         {Name: "sys.shell", Handler: okHandler(&n)},
		"traversal in name": {Name: "../request.schema", Handler: okHandler(&n)},
		"no handler":        {Name: "sys.info"},
		"both handlers": {Name: "sys.info", Handler: okHandler(&n),
			Stream: func(context.Context, json.RawMessage, func(any) error) error { return nil }},
		"stream declared as plain": {Name: "sys.metrics.stream", Handler: okHandler(&n)},
		"plain declared as stream": {Name: "sys.info",
			Stream: func(context.Context, json.RawMessage, func(any) error) error { return nil }},
	} {
		if err := New(&audit.Memory{}).Register(op); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
	r := New(&audit.Memory{})
	if err := r.Register(Op{Name: "sys.info", Handler: okHandler(&n)}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Op{Name: "sys.info", Handler: okHandler(&n)}); err == nil {
		t.Error("duplicate registered")
	}
}

func TestInvokeValidatesBeforeRunning(t *testing.T) {
	mem := &audit.Memory{}
	r := New(mem)
	calls := 0
	if err := r.Register(Op{Name: "zfs.snapshot.list", Handler: okHandler(&calls)}); err != nil {
		t.Fatal(err)
	}

	if _, aerr := r.Invoke(context.Background(), "zfs.snapshot.list", req(`{"dataset":"testpool/nas"}`)); aerr != nil {
		t.Fatalf("valid request rejected: %v", aerr)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d", calls)
	}

	secret := "testpool; cat /etc/shadow"
	for _, params := range []string{
		`{"dataset":"` + secret + `"}`, `{"dataset":"testpool","recursive":"yes"}`, `{"dataset":7}`, `[]`, `"x"`, `{`, `null`,
	} {
		_, aerr := r.Invoke(context.Background(), "zfs.snapshot.list", req(params))
		if aerr == nil || aerr.Code != apierr.InvalidParams {
			t.Errorf("%s: got %v, want invalid_params", params, aerr)
			continue
		}
		if strings.Contains(aerr.Message, "shadow") {
			t.Errorf("error message echoes the input: %s", aerr.Message)
		}
	}
	if calls != 1 {
		t.Errorf("handler ran on invalid input (%d calls)", calls)
	}

	if _, aerr := r.Invoke(context.Background(), "zfs.pool.destroy", req(`{}`)); aerr == nil || aerr.Code != apierr.UnknownOp {
		t.Errorf("unknown operation: %v", aerr)
	}

	entries := mem.Entries()
	if len(entries) != 9 {
		t.Fatalf("audit entries = %d, want 9 (every request, accepted or not)", len(entries))
	}
	if !entries[0].OK || entries[1].OK || entries[1].ErrorCode != apierr.InvalidParams || entries[8].ErrorCode != apierr.UnknownOp {
		t.Errorf("unexpected audit trail: %+v", entries)
	}
	if entries[1].User != "admin" || entries[1].RequestID != "r1" || entries[1].Client != "ananas-api" {
		t.Errorf("rejected request lost its identity: %+v", entries[1])
	}
}

func TestEmptyParamsMeanEmptyObject(t *testing.T) {
	r := New(&audit.Memory{})
	var got string
	_ = r.Register(Op{Name: "sys.info", Handler: func(_ context.Context, p json.RawMessage) (any, error) {
		got = string(p)
		return nil, nil
	}})
	if _, aerr := r.Invoke(context.Background(), "sys.info", Request{ID: "r", User: "u"}); aerr != nil || got != "{}" {
		t.Errorf("aerr=%v params=%q", aerr, got)
	}
}

func TestAuditFailureFailsClosed(t *testing.T) {
	mem := &audit.Memory{Err: errors.New("disk full")}
	r := New(mem)
	calls := 0
	_ = r.Register(Op{Name: "zfs.snapshot.list", Handler: okHandler(&calls)})
	res, aerr := r.Invoke(context.Background(), "zfs.snapshot.list", req(`{"dataset":"testpool"}`))
	if aerr == nil || aerr.Code != apierr.AuditFailed || res != nil {
		t.Errorf("result %v, error %v: an unaudited operation must not be answered", res, aerr)
	}

	streamed := 0
	_ = r.Register(Op{Name: "sys.metrics.stream", Stream: func(context.Context, json.RawMessage, func(any) error) error {
		streamed++
		return nil
	}})
	if aerr := r.InvokeStream(context.Background(), "sys.metrics.stream", req(`{}`), nil); aerr == nil || aerr.Code != apierr.AuditFailed {
		t.Errorf("stream error = %v", aerr)
	}
	if streamed != 0 {
		t.Error("a stream started without an audit record")
	}
}

func TestHandlerErrorsAreMapped(t *testing.T) {
	r := New(&audit.Memory{})
	_ = r.Register(
		Op{Name: "sys.info", Handler: func(context.Context, json.RawMessage) (any, error) {
			return nil, errors.New("unexpected")
		}},
		Op{Name: "smb.config.read", Handler: func(context.Context, json.RawMessage) (any, error) {
			return nil, apierr.New(apierr.ExecFailed, "testparm failed")
		}},
	)
	if _, aerr := r.Invoke(context.Background(), "sys.info", req(`{}`)); aerr == nil || aerr.Code != apierr.Internal {
		t.Errorf("plain error: %v", aerr)
	}
	if _, aerr := r.Invoke(context.Background(), "smb.config.read", req(`{}`)); aerr == nil || aerr.Code != apierr.ExecFailed {
		t.Errorf("typed error: %v", aerr)
	}
}

func TestKindMismatch(t *testing.T) {
	r := New(&audit.Memory{})
	n := 0
	_ = r.Register(
		Op{Name: "sys.info", Handler: okHandler(&n)},
		Op{Name: "sys.metrics.stream", Stream: func(context.Context, json.RawMessage, func(any) error) error { n++; return nil }},
	)
	if _, aerr := r.Invoke(context.Background(), "sys.metrics.stream", req(`{}`)); aerr == nil || aerr.Code != apierr.BadRequest {
		t.Errorf("Invoke on a stream: %v", aerr)
	}
	if aerr := r.InvokeStream(context.Background(), "sys.info", req(`{}`), nil); aerr == nil || aerr.Code != apierr.BadRequest {
		t.Errorf("InvokeStream on a plain operation: %v", aerr)
	}
	if n != 0 {
		t.Errorf("handlers ran %d times", n)
	}
	if !r.IsStream("sys.metrics.stream") || r.IsStream("sys.info") || r.IsStream("nope") {
		t.Error("IsStream is wrong")
	}
	if list := r.List(); len(list) != 2 || list[0].Name != "sys.info" || !list[1].Stream {
		t.Errorf("List = %+v", list)
	}
}

func TestWritesOfAFamilyAreSerialised(t *testing.T) {
	for name, want := range map[string]bool{"zfs.dataset.list": true, "smb.sessions.list": true, "sys.info": true,
		"zfs.pool.status": true, "smb.config.read": true, "smb.config.apply": false, "users.user.create": false} {
		if readOnly(name) != want {
			t.Errorf("readOnly(%s) = %v", name, !want)
		}
	}
}

// Two writes of one family run one after the other; a read of the same family does not wait for them.
func TestWriteLockBlocksOnlyWrites(t *testing.T) {
	r := New(&audit.Memory{})
	inside, release := make(chan struct{}, 2), make(chan struct{})
	blocking := func(context.Context, json.RawMessage) (any, error) {
		inside <- struct{}{}
		<-release
		return map[string]any{"name": "x"}, nil
	}
	n := 0
	if err := r.Register(Op{Name: "users.group.delete", Handler: blocking}, Op{Name: "users.group.create", Handler: blocking},
		Op{Name: "smb.sessions.list", Handler: okHandler(&n)}); err != nil {
		t.Fatal(err)
	}
	go r.Invoke(context.Background(), "users.group.delete", req(`{"name":"a","confirm_name":"a"}`))
	<-inside
	go r.Invoke(context.Background(), "users.group.create", req(`{"name":"a","gid":2000}`))
	select {
	case <-inside:
		t.Fatal("a second write of the family started while the first was running")
	case <-time.After(100 * time.Millisecond):
	}
	r.Invoke(context.Background(), "smb.sessions.list", req(`{}`)) // returns although the users lock is held
	close(release)
	<-inside
}

// A handler panic is answered as an internal error, audited, and releases the family lock.
func TestHandlerPanicIsAuditedAndAnswered(t *testing.T) {
	mem := &audit.Memory{}
	r := New(mem)
	_ = r.Register(Op{Name: "smb.config.apply", Handler: func(context.Context, json.RawMessage) (any, error) {
		panic("boom")
	}})
	for i := 0; i < 2; i++ { // the second call would hang if the lock were kept
		if _, aerr := r.Invoke(context.Background(), "smb.config.apply", req(`{"shares":[]}`)); aerr == nil || aerr.Code != apierr.Internal {
			t.Fatalf("panic answered with %v", aerr)
		}
	}
	e := mem.Entries()
	if len(e) != 2 || e[0].OK || e[0].ErrorCode != apierr.Internal || e[0].Op != "smb.config.apply" {
		t.Errorf("audit: %+v", e)
	}
}

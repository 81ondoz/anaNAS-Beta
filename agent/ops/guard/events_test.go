// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/registry"
)

// ask calls guard.events through the registry, as the server does, from any goroutine.
func (b *bench) ask(ctx context.Context, params string) (eventsResult, *apierr.Error) {
	req := registry.Request{ID: "test-1", User: "tester", Client: "ananas-api", Params: json.RawMessage(params)}
	res, aerr := b.h.Reg.Invoke(ctx, "guard.events", req)
	if aerr != nil {
		return eventsResult{}, aerr
	}
	return res.(eventsResult), nil
}

// audited counts the audit records of guard.events.
func (b *bench) audited() (ok, failed int) {
	for _, e := range b.h.Audit.Entries() {
		if e.Op != "guard.events" {
			continue
		}
		if e.OK {
			ok++
		} else {
			failed++
		}
	}
	return ok, failed
}

// attack makes the next step of the watcher block alice.
func (b *bench) attack() {
	b.onBlock("alice")
	var batch []Line
	first := b.now.Add(-30 * time.Second)
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("%s/f%d.txt", filepath.ToSlash(b.dir), i)
		batch = append(batch, auditLine(first.Add(time.Duration(i)*time.Second), "alice", "renameat", p+"|"+p+".x"))
	}
	b.src.next = [][]Line{batch}
}

// A call that waits is answered the moment the watcher writes an event, not at its deadline.
func TestEventsWaitIsAnsweredByAnEvent(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	type answer struct {
		res  eventsResult
		aerr *apierr.Error
	}
	got := make(chan answer, 1)
	start := time.Now()
	go func() {
		res, aerr := b.ask(context.Background(), `{"after":0,"limit":1,"wait_seconds":55}`)
		got <- answer{res, aerr}
	}()
	select {
	case a := <-got:
		t.Fatalf("answered with nothing to say: %+v %v", a.res, a.aerr)
	case <-time.After(300 * time.Millisecond):
	}
	if ok, failed := b.audited(); ok+failed != 0 {
		t.Errorf("a waiting call is already in the audit log: %d %d", ok, failed)
	}
	b.attack()
	b.g.Step(context.Background())
	select {
	case a := <-got:
		if a.aerr != nil || len(a.res.Events) != 1 || a.res.Events[0].Type != "detected" || a.res.LastSeq < 1 {
			t.Fatalf("answer: %+v %v", a.res, a.aerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event did not end the wait")
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("answered after %v", d)
	}
	// An answer with an event is a record like any other.
	if ok, failed := b.audited(); ok != 1 || failed != 0 {
		t.Errorf("audit records: %d ok, %d failed", ok, failed)
	}
}

// With nothing to say the wait ends at its deadline with an empty answer, and that answer is not written to the
// audit log; neither is the plain read that finds nothing. A refused call always is.
func TestEventsWaitEndsAtItsDeadlineUnrecorded(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	start := time.Now()
	res, aerr := b.ask(context.Background(), `{"after":0,"wait_seconds":1}`)
	if aerr != nil || res.Events == nil || len(res.Events) != 0 {
		t.Fatalf("answer: %+v %v", res, aerr)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 10*time.Second {
		t.Errorf("a wait of one second took %v", d)
	}
	if res, aerr = b.ask(context.Background(), `{"after":0}`); aerr != nil || len(res.Events) != 0 {
		t.Fatalf("plain read: %+v %v", res, aerr)
	}
	if ok, failed := b.audited(); ok+failed != 0 {
		t.Errorf("empty answers in the audit log: %d ok, %d failed", ok, failed)
	}

	for _, params := range []string{`{"wait_seconds":56}`, `{"wait_seconds":-1}`, `{"wait_seconds":"1"}`, `{"wait_seconds":1.5}`,
		`{"wait_seconds":1,"forever":true}`} {
		if _, aerr := b.ask(context.Background(), params); aerr == nil || aerr.Code != apierr.InvalidParams {
			t.Errorf("%s: %v", params, aerr)
		}
	}
	if ok, failed := b.audited(); ok != 0 || failed != 5 {
		t.Errorf("refused calls in the audit log: %d ok, %d failed", ok, failed)
	}

	// The events are there: answered at once, wait or not, and recorded.
	b.attack()
	b.g.Step(context.Background())
	start = time.Now()
	if res, aerr = b.ask(context.Background(), `{"after":0,"wait_seconds":55}`); aerr != nil || len(res.Events) == 0 {
		t.Fatalf("answer: %+v %v", res, aerr)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("events that were there took %v", d)
	}
	last := res.LastSeq
	if ok, failed := b.audited(); ok != 1 || failed != 5 {
		t.Errorf("audit records: %d ok, %d failed", ok, failed)
	}
	// Nothing after the last one: unrecorded again.
	if res, aerr = b.ask(context.Background(), fmt.Sprintf(`{"after":%d}`, last)); aerr != nil || len(res.Events) != 0 || res.LastSeq != last {
		t.Fatalf("after the last: %+v %v", res, aerr)
	}
	if ok, _ := b.audited(); ok != 1 {
		t.Errorf("audit records: %d ok", ok)
	}
}

// A damaged state is an error, and an error is always recorded.
func TestEventsFailureIsRecorded(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	b.attack()
	b.g.Step(context.Background())
	if err := b.mem.WriteFile(guardstate.StateFile, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, aerr := b.ask(context.Background(), `{"after":0,"wait_seconds":5}`); aerr == nil {
		t.Fatal("a damaged state was read")
	}
	if ok, failed := b.audited(); ok != 0 || failed != 1 {
		t.Errorf("audit records: %d ok, %d failed", ok, failed)
	}
}

// The wait belongs to its request: when the caller goes away it ends.
func TestEventsWaitEndsWithItsRequest(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = b.ask(ctx, `{"after":0,"wait_seconds":55}`)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the call outlived its request")
	}
	if n := b.g.waiters.Load(); n != 0 {
		t.Errorf("%d waiters left", n)
	}
}

// Only a few calls may wait at once: one more is answered at once, as a plain read.
func TestEventsWaitersAreBounded(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, maxEventWaiters)
	for i := 0; i < maxEventWaiters; i++ {
		go func() {
			_, _ = b.ask(ctx, `{"after":0,"wait_seconds":55}`)
			done <- struct{}{}
		}()
	}
	for start := time.Now(); b.g.waiters.Load() != maxEventWaiters; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%d calls wait", b.g.waiters.Load())
		}
	}
	start := time.Now()
	if res, aerr := b.ask(context.Background(), `{"after":0,"wait_seconds":55}`); aerr != nil || len(res.Events) != 0 {
		t.Fatalf("one more: %+v %v", res, aerr)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("one call too many waited %v", d)
	}
	// It holds no family lock: the rules can be changed while calls wait.
	applied := make(chan struct{})
	go func() {
		defer close(applied)
		req := registry.Request{ID: "test-2", User: "tester", Client: "ananas-api", Params: json.RawMessage(applyDocs)}
		if _, aerr := b.h.Reg.Invoke(context.Background(), "guard.apply", req); aerr != nil {
			t.Errorf("guard.apply while calls wait: %v", aerr)
		}
	}()
	select {
	case <-applied:
	case <-time.After(10 * time.Second):
		t.Fatal("guard.apply waited for the calls that wait")
	}
	cancel()
	for i := 0; i < maxEventWaiters; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a waiting call did not end")
		}
	}
}

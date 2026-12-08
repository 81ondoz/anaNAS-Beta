// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
)

// waitingHost answers guard.events as an agent with contract 1.16 does: a call with wait_seconds and
// nothing to give is held until an event is there or the time is over. It keeps what every call asked.
type waitingHost struct {
	mu    sync.Mutex
	asked []askedEvents
	stop  chan struct{}
}

type askedEvents struct {
	After int64 `json:"after"`
	Limit int   `json:"limit"`
	Wait  *int  `json:"wait_seconds"`
}

func (w *waitingHost) calls() (plain, waiting []askedEvents) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.asked {
		if a.Wait == nil {
			plain = append(plain, a)
		} else {
			waiting = append(waiting, a)
		}
	}
	return plain, waiting
}

// install replaces the guard.events of g. With refuse set the host is an agent before contract 1.16.
func (w *waitingHost) install(t *testing.T, e *env, g *fakeGuard, refuse bool) {
	w.stop = make(chan struct{})
	t.Cleanup(func() { close(w.stop) })
	answer := func(in askedEvents) map[string]any {
		g.mu.Lock()
		defer g.mu.Unlock()
		out := []map[string]any{}
		last := int64(0)
		for _, ev := range g.events {
			seq := ev["seq"].(int64)
			last = seq
			if seq > in.After && len(out) < in.Limit {
				out = append(out, ev)
			}
		}
		return map[string]any{"events": out, "last_seq": last}
	}
	e.agent.SetHandler("guard.events", func(p json.RawMessage) (any, error) {
		var in askedEvents
		_ = json.Unmarshal(p, &in)
		w.mu.Lock()
		w.asked = append(w.asked, in)
		w.mu.Unlock()
		if in.Wait == nil {
			return answer(in), nil
		}
		if refuse {
			return nil, agenttest.Fail("invalid_params", "invalid parameters")
		}
		deadline := time.After(time.Duration(*in.Wait) * time.Second)
		for {
			res := answer(in)
			if len(res["events"].([]map[string]any)) > 0 {
				return res, nil
			}
			select {
			case <-deadline:
				return res, nil
			case <-w.stop:
				return res, nil
			case <-time.After(5 * time.Millisecond):
			}
		}
	})
}

// until waits for cond, at most five seconds.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for start := time.Now(); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// The loop asks the host to hold guard.events open: an incident is mirrored the moment the host writes it, with a
// pause between rounds that would otherwise make it wait half a minute.
func TestGuardLoopWaitsOnTheHost(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	w := &waitingHost{}
	w.install(t, e, g, false)
	e.guard.Tick, e.guard.Wait, e.guard.Reconcile = 30*time.Second, 20*time.Second, time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.guard.Loop(ctx)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the loop did not end with its context")
		}
	}()

	until(t, "the call that waits", func() bool { _, waiting := w.calls(); return len(waiting) == 1 })
	_, waiting := w.calls()
	if a := waiting[0]; a.After != 0 || a.Limit != 1 || *a.Wait != 20 {
		t.Errorf("the call that waits: after %d, limit %d, wait %d", a.After, a.Limit, *a.Wait)
	}
	if n := e.eventTypes()["guard.incident.opened"]; n != 0 {
		t.Fatalf("an incident before any: %d", n)
	}
	start := time.Now()
	g.block("g1", "mallory")
	until(t, "the incident in the interface", func() bool { return e.eventTypes()["guard.incident.opened"] == 1 })
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the incident took %v to arrive", d)
	}
	// The next wait starts after what was mirrored.
	until(t, "the next call that waits", func() bool { _, waiting := w.calls(); return len(waiting) == 2 })
	_, waiting = w.calls()
	if a := waiting[1]; a.After != 3 {
		t.Errorf("the next call waits after %d", a.After)
	}
}

// A full read is due every Reconcile: the wait never goes beyond it.
func TestGuardLoopWaitStopsForTheFullRead(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	w := &waitingHost{}
	w.install(t, e, g, false)
	e.guard.Tick, e.guard.Wait, e.guard.Reconcile = 10*time.Millisecond, 50*time.Second, 2*time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.guard.Loop(ctx)
	}()
	until(t, "the call that waits", func() bool { _, waiting := w.calls(); return len(waiting) >= 1 })
	_, waiting := w.calls()
	if got := *waiting[0].Wait; got < 1 || got > 2 {
		t.Errorf("asked to wait %d s with a full read due in 2 s", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the loop did not end with its context")
	}
}

// An agent before contract 1.16 refuses the parameter: it is asked once, then read every Tick as before.
func TestGuardLoopWithAHostThatCannotWait(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	w := &waitingHost{}
	w.install(t, e, g, true)
	e.guard.Tick, e.guard.Wait, e.guard.Reconcile = 10*time.Millisecond, 20*time.Second, time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.guard.Loop(ctx)
	}()
	until(t, "the plain reads", func() bool { plain, _ := w.calls(); return len(plain) >= 6 })
	g.block("g1", "mallory")
	until(t, "the incident in the interface", func() bool { return e.eventTypes()["guard.incident.opened"] == 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the loop did not end with its context")
	}
	if _, waiting := w.calls(); len(waiting) != 1 {
		t.Errorf("asked to wait %d times", len(waiting))
	}
}

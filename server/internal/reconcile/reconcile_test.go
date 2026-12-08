// SPDX-License-Identifier: AGPL-3.0-only

package reconcile

import (
	"context"
	"errors"
	"testing"
)

// fakeResource wants host == want and needs one action per missing unit.
type fakeResource struct {
	name        string
	host, want  int
	planErr     error
	applyErr    error
	ineffective bool // Apply succeeds but changes nothing
}

func (f *fakeResource) Name() string { return f.name }

func (f *fakeResource) Plan(context.Context) ([]Action, error) {
	if f.planErr != nil {
		return nil, f.planErr
	}
	var out []Action
	for i := f.host; i < f.want; i++ {
		out = append(out, Action{Description: f.name + " +1", Apply: func(context.Context) error {
			if f.applyErr != nil {
				return f.applyErr
			}
			if !f.ineffective {
				f.host++
			}
			return nil
		}})
	}
	return out, nil
}

func TestRun(t *testing.T) {
	ok := &fakeResource{name: "ok", want: 2}
	same := &fakeResource{name: "same", host: 1, want: 1}
	broken := &fakeResource{name: "broken", planErr: errors.New("agent unavailable")}
	failing := &fakeResource{name: "failing", want: 1, applyErr: errors.New("exec_failed")}
	stuck := &fakeResource{name: "stuck", want: 1, ineffective: true}
	r := New()
	for _, res := range []Resource{ok, same, broken, failing, stuck} {
		r.Register(res)
	}

	dry, err := r.Run(context.Background(), true, nil)
	if err != nil || dry.Converged || ok.host != 0 || len(dry.Resources[0].Planned) != 2 || dry.Resources[0].Applied != 0 {
		t.Fatalf("dry run changed something or reported wrongly: %+v %v", dry, err)
	}

	var seen []string
	rep, err := r.Run(context.Background(), false, func(_, _ int, name string) { seen = append(seen, name) })
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 5 || seen[0] != "ok" || seen[4] != "stuck" {
		t.Fatalf("progress order: %v", seen)
	}
	by := map[string]ResourceReport{}
	for _, rr := range rep.Resources {
		by[rr.Name] = rr
	}
	if rr := by["ok"]; rr.Applied != 2 || len(rr.Drift) != 0 || rr.Error != "" || ok.host != 2 {
		t.Fatalf("ok: %+v", rr)
	}
	if rr := by["same"]; len(rr.Planned) != 0 || rr.Applied != 0 || rr.Error != "" {
		t.Fatalf("same: %+v", rr)
	}
	if rr := by["broken"]; rr.Error != "plan: agent unavailable" {
		t.Fatalf("broken: %+v", rr)
	}
	if rr := by["failing"]; rr.Applied != 0 || rr.Error != "failing +1: exec_failed" {
		t.Fatalf("failing: %+v", rr)
	}
	if rr := by["stuck"]; rr.Applied != 1 || len(rr.Drift) != 1 {
		t.Fatalf("stuck: the missing convergence was not noticed: %+v", rr)
	}
	if rep.Converged {
		t.Fatal("run with failures reported as converged")
	}

	// With only healthy resources a second run has nothing to do.
	r2 := New()
	r2.Register(ok)
	r2.Register(same)
	rep, _ = r2.Run(context.Background(), false, nil)
	if !rep.Converged || len(rep.Resources[0].Planned) != 0 {
		t.Fatalf("second run: %+v", rep)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Run(ctx, false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled run: %v", err)
	}
}

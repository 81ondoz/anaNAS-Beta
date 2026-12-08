// SPDX-License-Identifier: AGPL-3.0-only

// Package reconcile turns the desired state kept in the database into agent operations.
//
// provides the skeleton: the engine, its contract and the job that runs it. The resources (datasets and
// their properties in users, shares and exports in ...) register themselves. Each
// resource compares what the database wants with what the host reports and returns the actions that close
// the gap; the engine applies them and then plans again, to check that the host really converged — so a file
// altered by hand or by an upgrade returns to the expected state, and a failed change is noticed.
package reconcile

import (
	"context"
	"fmt"
	"sync"
)

// Action is one change to make on the host.
type Action struct {
	Description string // shown to the user, for example "Set quota of tank/nas/photos to 500 GiB"
	Apply       func(ctx context.Context) error
}

// Resource is one area of desired state.
type Resource interface {
	// Name identifies the resource in reports, for example "smb.shares".
	Name() string
	// Plan reads the desired state and the host and returns the actions needed, none when they agree.
	// It must not change anything.
	Plan(ctx context.Context) ([]Action, error)
}

// ResourceReport is the outcome for one resource.
type ResourceReport struct {
	Name    string   `json:"name"`
	Planned []string `json:"planned"` // descriptions of the actions that were needed
	Applied int      `json:"applied"`
	Drift   []string `json:"drift"` // actions still needed after applying: the host did not converge
	Error   string   `json:"error,omitempty"`
}

// Report is the outcome of a run.
type Report struct {
	DryRun    bool             `json:"dry_run"`
	Resources []ResourceReport `json:"resources"`
	Converged bool             `json:"converged"` // nothing left to do and no error
}

// Reconciler runs the registered resources, one run at a time.
type Reconciler struct {
	mu        sync.Mutex
	resources []Resource
	run       sync.Mutex
}

// New returns an empty Reconciler.
func New() *Reconciler { return &Reconciler{} }

// Register adds a resource. Resources run in registration order (pools before datasets before shares).
func (r *Reconciler) Register(res Resource) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resources = append(r.resources, res)
}

// Names lists the registered resources.
func (r *Reconciler) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.resources))
	for _, res := range r.resources {
		out = append(out, res.Name())
	}
	return out
}

func describe(actions []Action) []string {
	out := make([]string, 0, len(actions))
	for _, a := range actions {
		out = append(out, a.Description)
	}
	return out
}

// Run plans every resource and, unless dryRun is set, applies the actions and verifies the result. A failing
// resource does not stop the others. progress, when not nil, is called before each resource.
func (r *Reconciler) Run(ctx context.Context, dryRun bool, progress func(done, total int, name string)) (*Report, error) {
	r.run.Lock()
	defer r.run.Unlock()
	r.mu.Lock()
	resources := append([]Resource(nil), r.resources...)
	r.mu.Unlock()

	report := &Report{DryRun: dryRun, Resources: []ResourceReport{}, Converged: true}
	for i, res := range resources {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if progress != nil {
			progress(i, len(resources), res.Name())
		}
		rr := ResourceReport{Name: res.Name(), Planned: []string{}, Drift: []string{}}
		actions, err := res.Plan(ctx)
		if err != nil {
			rr.Error = "plan: " + err.Error()
		} else {
			rr.Planned = describe(actions)
			if dryRun {
				rr.Drift = rr.Planned
			} else {
				for _, a := range actions {
					if err := a.Apply(ctx); err != nil {
						rr.Error = fmt.Sprintf("%s: %v", a.Description, err)
						break
					}
					rr.Applied++
				}
				if rr.Error == "" && len(actions) > 0 {
					left, err := res.Plan(ctx)
					if err != nil {
						rr.Error = "verify: " + err.Error()
					} else {
						rr.Drift = describe(left)
					}
				}
			}
		}
		if rr.Error != "" || len(rr.Drift) > 0 {
			report.Converged = false
		}
		report.Resources = append(report.Resources, rr)
	}
	return report, nil
}

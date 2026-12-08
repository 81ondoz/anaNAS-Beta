// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"slices"
	"testing"
)

// the session lists the capabilities of the role, and events carry their type, severity and object.
func TestCapabilitiesAndTypedEvents(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	v := e.viewer()

	type session struct {
		User struct {
			Capabilities []string `json:"capabilities"`
		} `json:"user"`
	}
	var as, vs session
	a.expect(200, a.do("GET", "/api/v1/auth/session", nil)).into(t, &as)
	v.expect(200, v.do("GET", "/api/v1/auth/session", nil)).into(t, &vs)
	// Review L8: the user list, the SMB sessions and everyone's jobs and events are for administrators.
	for _, c := range []string{"shares.write", "storage.destroy", "system.write", "users.write", "snapshots.destroy",
		"users.read", "shares.sessions", "system.audit"} {
		if !slices.Contains(as.User.Capabilities, c) {
			t.Errorf("admin lacks %s: %v", c, as.User.Capabilities)
		}
		if slices.Contains(vs.User.Capabilities, c) {
			t.Errorf("viewer holds %s", c)
		}
	}
	for _, c := range []string{"shares.read", "storage.read", "system.read", "snapshots.read"} {
		if !slices.Contains(vs.User.Capabilities, c) {
			t.Errorf("viewer lacks %s: %v", c, vs.User.Capabilities)
		}
	}

	var ev struct {
		Events []struct {
			Type     string `json:"type"`
			Severity string `json:"severity"`
			Kind     string `json:"kind"`
			Object   *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"object"`
		} `json:"events"`
	}
	a.expect(200, a.do("GET", "/api/v1/events", nil)).into(t, &ev)
	found := false
	for _, x := range ev.Events {
		if x.Type == "auth.login" {
			found = true
			if x.Kind != x.Type || x.Severity != "info" || x.Object == nil || x.Object.Type != "user" || x.Object.ID == "" {
				t.Fatalf("auth.login event not typed: %+v", x)
			}
		}
	}
	if !found {
		t.Fatal("no auth.login event")
	}
}

// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/optest"
)

func TestValidFolder(t *testing.T) {
	for _, ok := range []string{"", "Contracts", "Contracts/2026", "a b/c.d"} {
		if !validFolder(ok) {
			t.Errorf("refused %q", ok)
		}
	}
	for _, bad := range []string{"/abs", "..", "../x", "a/../b", "a/", "./a", ".", ".zfs/snapshot", ".recycle/alice",
		".ananas-upload", "a\nb", "a//b"} {
		if validFolder(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, name := range optest.MaliciousNames {
		if validFolder(name) && (name == ".." || strings.HasPrefix(name, "/") || strings.Contains(name, "..")) {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestLockable(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	h := time.Hour
	cases := []struct {
		changed, since time.Time
		want           bool
	}{
		{now.Add(-30 * time.Minute), time.Time{}, false},          // in the grace
		{now.Add(-2 * h), time.Time{}, true},                      // full sweep: every file past the grace
		{now.Add(-2 * h), now.Add(-time.Minute), false},           // its grace ended before the last sweep: done then
		{now.Add(-61 * time.Minute), now.Add(-time.Minute), true}, // its grace ended since the last sweep
	}
	for i, c := range cases {
		if got := lockable(c.changed, h, now, c.since); got != c.want {
			t.Errorf("case %d: %v", i, got)
		}
	}
}

// guard.apply takes the write-once rules whether detection is on or not, and refuses bad ones.
func TestApplyWormRules(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", `{"enabled":false,"shares":[],"worm":[{"dataset":"testpool/nas/docs","folder":"Contracts","grace_seconds":3600}]}`, nil)
	rules, err := guardstate.WormFor(b.sys.Files, "testpool/nas/docs")
	if err != nil || len(rules) != 1 || rules[0].Folder != "Contracts" || rules[0].Path == "" {
		t.Fatalf("rules %+v %v", rules, err)
	}
	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if len(st.Rules.Worm) != 1 || st.Worm.Errors == nil {
		t.Errorf("status %+v", st)
	}
	for _, p := range []string{
		`{"enabled":false,"shares":[],"worm":[{"dataset":"testpool/nas/docs","folder":"../x","grace_seconds":3600}]}`,
		`{"enabled":false,"shares":[],"worm":[{"dataset":"testpool/nas/docs","folder":"","grace_seconds":59}]}`,
		`{"enabled":false,"shares":[],"worm":[{"dataset":"testpool/nas/docs","folder":"a","grace_seconds":60},{"dataset":"testpool/nas/docs","folder":"a","grace_seconds":70}]}`,
	} {
		b.h.Fail("guard.apply", p, apierr.InvalidParams)
	}
	b.h.Fail("guard.apply", `{"enabled":false,"shares":[],"worm":[{"dataset":"other/x","folder":"","grace_seconds":3600}]}`,
		apierr.ForbiddenPool, apierr.InvalidParams, apierr.NotFound)
}

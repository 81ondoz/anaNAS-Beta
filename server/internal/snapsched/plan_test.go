// SPDX-License-Identifier: AGPL-3.0-only

package snapsched

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var manual = []string{"before-upgrade", "autosnap_2026-01-01_daily", "ananas-hourly-garbage",
	"ananas-hourly-20260101-0000x", "ananas-hourly-20261301-0000", "ananas-daily-20260230-0000",
	"Ananas-hourly-20260101-0000", "ananas-hourly-20260101-0000 "}

func utc(y int, m time.Month, d, h, mi int) time.Time {
	return time.Date(y, m, d, h, mi, 0, 0, time.UTC)
}

func count(snaps map[string]bool, class string) int {
	n := 0
	for name := range snaps {
		if c, _, ok := parse(name); ok && c == class {
			n++
		}
	}
	return n
}

func list(set map[string]bool) []Snap {
	var out []Snap
	for n := range set {
		out = append(out, Snap{Name: n})
	}
	return out
}

func TestPlanWalkOver40Days(t *testing.T) {
	p := Policy{Dataset: "tank/a", Enabled: true, Hourly: 24, Daily: 7, Weekly: 4, Monthly: 3}
	set := map[string]bool{}
	for _, m := range manual {
		set[m] = true
	}
	start := utc(2026, 1, 1, 0, 0)
	hourlyCreates := 0
	for i := 0; i < 40*24*60; i++ {
		now := start.Add(time.Duration(i) * time.Minute)
		create, destroy := Plan(now, p, list(set))
		for _, d := range destroy {
			if slices.Contains(manual, d) || !set[d] {
				t.Fatalf("destroy of %q at %v", d, now)
			}
			delete(set, d)
		}
		for _, c := range create {
			set[c] = true
			if strings.HasPrefix(c, "ananas-hourly-") {
				hourlyCreates++
			}
		}
		for class, max := range map[string]int{"hourly": 24, "daily": 7, "weekly": 4, "monthly": 3} {
			if n := count(set, class); n > max {
				t.Fatalf("%s: %d > %d at %v", class, n, max, now)
			}
		}
	}
	if hourlyCreates != 40*24 {
		t.Fatalf("hourly creates = %d, want %d", hourlyCreates, 40*24)
	}
	for _, m := range manual {
		if !set[m] {
			t.Fatalf("%s was deleted", m)
		}
	}
	if count(set, "hourly") != 24 || count(set, "daily") != 7 || count(set, "weekly") != 4 || count(set, "monthly") != 2 {
		t.Fatalf("final counts h=%d d=%d w=%d m=%d", count(set, "hourly"), count(set, "daily"), count(set, "weekly"), count(set, "monthly"))
	}
}

func TestPlanGapIsNotABurst(t *testing.T) {
	p := Policy{Enabled: true, Hourly: 24, Daily: 7, Weekly: 4, Monthly: 3}
	existing := []Snap{{Name: "ananas-hourly-20260110-0900"}, {Name: "ananas-daily-20260110-0900"},
		{Name: "ananas-weekly-20260105-0900"}, {Name: "ananas-monthly-20251201-0900"}}
	create, destroy := Plan(utc(2026, 1, 13, 9, 30), p, existing)
	if len(create) != 4 || len(destroy) != 0 {
		t.Fatalf("create=%v destroy=%v", create, destroy)
	}
}

func TestPlanClockBack(t *testing.T) {
	p := Policy{Enabled: true, Hourly: 2, Daily: 1}
	existing := []Snap{
		{Name: "ananas-hourly-20260110-0900"}, {Name: "ananas-hourly-20260110-0800"}, {Name: "ananas-hourly-20260110-0700"},
		{Name: "ananas-daily-20260110-0000"},
	}
	// now is two hours before the newest snapshot
	create, destroy := Plan(utc(2026, 1, 10, 7, 30), p, existing)
	if len(create) != 0 {
		t.Fatalf("create=%v", create)
	}
	if len(destroy) != 0 {
		t.Fatalf("destroy=%v", destroy) // 0700 is the only past one; 0800/0900 are future and untouched
	}
}

func TestPlanKeepZeroAndDisabled(t *testing.T) {
	existing := []Snap{{Name: "ananas-daily-20260101-0000"}, {Name: "ananas-daily-20260102-0000"}}
	c, d := Plan(utc(2026, 1, 5, 0, 0), Policy{Enabled: true, Hourly: 0}, existing)
	if len(c) != 0 || len(d) != 0 {
		t.Fatalf("keep 0: %v %v", c, d)
	}
	c, d = Plan(utc(2026, 1, 5, 0, 0), Policy{Hourly: 5, Daily: 1}, existing)
	if len(c) != 0 || len(d) != 0 {
		t.Fatalf("disabled: %v %v", c, d)
	}
}

func TestPlanBoundaries(t *testing.T) {
	p := Policy{Enabled: true, Weekly: 4, Monthly: 3}
	// Sunday 2026-01-04 23:59 and Monday 2026-01-05 00:00 are different ISO weeks.
	existing := []Snap{{Name: "ananas-weekly-20260104-2359"}, {Name: "ananas-monthly-20260131-2359"}}
	c, _ := Plan(utc(2026, 1, 4, 23, 59), p, existing)
	if len(c) != 0 {
		t.Fatalf("same week/month: %v", c)
	}
	c, _ = Plan(utc(2026, 1, 5, 0, 0), p, existing)
	if !slices.Equal(c, []string{"ananas-weekly-20260105-0000"}) {
		t.Fatalf("new week: %v", c)
	}
	c, _ = Plan(utc(2026, 2, 1, 0, 0), p, existing)
	if !slices.Equal(c, []string{"ananas-weekly-20260201-0000", "ananas-monthly-20260201-0000"}) {
		t.Fatalf("new month: %v", c)
	}
}

func TestPlanDestroysOldestOnly(t *testing.T) {
	p := Policy{Enabled: true, Daily: 2}
	existing := []Snap{{Name: "ananas-daily-20260101-0000"}, {Name: "ananas-daily-20260102-0000"}, {Name: "ananas-daily-20260103-0000"}, {Name: "manual"}}
	c, d := Plan(utc(2026, 1, 3, 12, 0), p, existing)
	if len(c) != 0 || !slices.Equal(d, []string{"ananas-daily-20260101-0000"}) {
		t.Fatalf("c=%v d=%v", c, d)
	}
}

func TestPlanNeverDestroysHeld(t *testing.T) {
	p := Policy{Enabled: true, Daily: 2}
	existing := []Snap{{Name: "ananas-daily-20260101-0000", Holds: 1}, {Name: "ananas-daily-20260102-0000"},
		{Name: "ananas-daily-20260103-0000"}, {Name: "ananas-daily-20260104-0000"}}
	c, d := Plan(utc(2026, 1, 4, 12, 0), p, existing)
	// The held snapshot is never destroyed; it still counts, so 0102 is beyond keep and goes.
	if len(c) != 0 || !slices.Equal(d, []string{"ananas-daily-20260102-0000"}) {
		t.Fatalf("c=%v d=%v", c, d)
	}
}

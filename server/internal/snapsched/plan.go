// SPDX-License-Identifier: AGPL-3.0-only

// Package snapsched creates ZFS snapshots on a schedule and prunes the ones it created.
package snapsched

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"
)

// Policy is the schedule of one dataset. A count of 0 switches that class off.
type Policy struct {
	Dataset   string `json:"dataset"`
	Recursive bool   `json:"recursive"`
	Enabled   bool   `json:"enabled"`
	Hourly    int    `json:"hourly"`  // max 720
	Daily     int    `json:"daily"`   // max 366
	Weekly    int    `json:"weekly"`  // max 104
	Monthly   int    `json:"monthly"` // max 120
}

// Snap is an existing snapshot; Name is the part after '@'. Created is informational: periods come from names.
type Snap struct {
	Name    string
	Created time.Time
	Holds   int // a held snapshot is never destroyed
}

var classes = []string{"hourly", "daily", "weekly", "monthly"}

var nameRe = regexp.MustCompile(`^ananas-(hourly|daily|weekly|monthly)-(\d{8}-\d{4})$`)

// parse returns the class and name timestamp of a snapshot created by the scheduler.
func parse(name string) (class string, t time.Time, ok bool) {
	m := nameRe.FindStringSubmatch(name)
	if m == nil {
		return "", time.Time{}, false
	}
	t, err := time.ParseInLocation("20060102-1504", m[2], time.UTC)
	if err == nil && t.Format("20060102-1504") != m[2] {
		err = errors.New("date does not round-trip")
	}
	if err != nil {
		return "", time.Time{}, false
	}
	return m[1], t, true
}

// period identifies the period of t for a class.
func period(class string, t time.Time) string {
	switch class {
	case "hourly":
		return t.Format("2006010215")
	case "daily":
		return t.Format("20060102")
	case "weekly":
		y, w := t.ISOWeek()
		return fmt.Sprintf("%d-%02d", y, w)
	}
	return t.Format("200601")
}

func (p Policy) keep(class string) int {
	switch class {
	case "hourly":
		return p.Hourly
	case "daily":
		return p.Daily
	case "weekly":
		return p.Weekly
	}
	return p.Monthly
}

// Plan returns the snapshot names to create now and the existing ones to destroy. It only ever names
// snapshots that match the scheduler's own pattern, and ignores those stamped after now.
func Plan(now time.Time, p Policy, existing []Snap) (create, destroy []string) {
	if !p.Enabled {
		return nil, nil
	}
	now = now.UTC().Truncate(time.Minute)
	for _, class := range classes {
		keep := p.keep(class)
		if keep <= 0 {
			continue
		}
		type item struct {
			name string
			held bool
			ts   time.Time
		}
		var past []item
		inPeriod := false
		for _, s := range existing {
			c, ts, ok := parse(s.Name)
			if !ok || c != class {
				continue
			}
			if period(class, ts) == period(class, now) {
				inPeriod = true
			}
			if !ts.After(now) {
				past = append(past, item{s.Name, s.Holds > 0, ts})
			}
		}
		if !inPeriod {
			create = append(create, fmt.Sprintf("ananas-%s-%s", class, now.Format("20060102-1504")))
			keep-- // the new snapshot is the newest and counts toward keep
		}
		sort.Slice(past, func(i, j int) bool { return past[i].ts.After(past[j].ts) })
		for i := keep; i >= 0 && i < len(past); i++ {
			if !past[i].held {
				destroy = append(destroy, past[i].name)
			}
		}
	}
	return create, destroy
}

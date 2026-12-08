// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
)

// Error codes of a cloud run, in the job's end line.
const (
	CodeMaxDelete = "max_delete"      // stopped by --max-delete before deleting anything more
	CodeResync    = "resync_required" // a two-way task needs a resync the user must ask for
	CodeAuth      = "auth_required"   // the account must sign in again
)

// Result is the end of a successful run.
type Result struct {
	DryRun    bool     `json:"dry_run"`
	Transfers int64    `json:"transfers"`
	Bytes     int64    `json:"bytes"`
	Deletes   int64    `json:"deletes"`
	Errors    int64    `json:"errors"`
	Conflicts []string `json:"conflicts"`
	// Preview lists what a dry run would do (at most maxPreview entries).
	Preview []Change `json:"preview,omitempty"`
}

// Change is one action of a dry run.
type Change struct {
	Action string `json:"action"`
	Path   string `json:"path"`
}

const (
	maxPreview = 1000
	maxWarn    = 100
)

// logLine is one line of rclone --use-json-log.
type logLine struct {
	Level  string `json:"level"`
	Msg    string `json:"msg"`
	Object string `json:"object"`
	Stats  *struct {
		Bytes          int64 `json:"bytes"`
		TotalBytes     int64 `json:"totalBytes"`
		Transfers      int64 `json:"transfers"`
		TotalTransfers int64 `json:"totalTransfers"`
		Deletes        int64 `json:"deletes"`
		Errors         int64 `json:"errors"`
		Checks         int64 `json:"checks"`
		TotalChecks    int64 `json:"totalChecks"`
	} `json:"stats"`
}

var (
	dryRe  = regexp.MustCompile(`^Skipped (\w+)`)
	ansiRe = regexp.MustCompile("\x1b\\[[0-9;]*m")
	// bisync names each conflict in a notice "- WARNING  New or changed in both paths  - <path>" (rclone v1.75).
	conflictRe = regexp.MustCompile(`New or changed in both paths\s+-\s+(.+)$`)
)

// Starter starts the rclone process of a job; the production one is exec (exec_linux.go).
type Starter func(ctx context.Context, home string, args []string) (logs io.Reader, wait func() error, err error)

// RunJob is the body of a cloud job ("ananas-agent fs-job" for a cloud.* kind): systemd has already applied
// the credentials of the task's account. It runs rclone, turns its JSON log into progress and warnings, and
// ends with a Result or one of the error codes above.
func RunJob(ctx context.Context, env string, w io.Writer, start Starter) error {
	spec, err := jobs.DecodeSpec(env)
	if err != nil {
		return err
	}
	rep := &jobs.Reporter{W: w, Now: time.Now}
	var runs []RunSpec // a list (a backup upload, a resync); a single run from an agent before 0.6.2
	if err = json.Unmarshal(spec.Params, &runs); err != nil {
		var one RunSpec
		err = json.Unmarshal(spec.Params, &one)
		runs = []RunSpec{one}
	}
	if err != nil || len(runs) == 0 {
		rep.End(nil, apierr.New(apierr.InvalidParams, "invalid job parameters"))
		return err
	}
	total := Result{Conflicts: []string{}, DryRun: runs[0].DryRun}
	for _, r := range runs {
		res, err := runOne(ctx, r, rep, start)
		if err != nil {
			rep.End(nil, err)
			return err
		}
		total.Transfers += res.Transfers
		total.Bytes += res.Bytes
		total.Deletes += res.Deletes
		total.Errors += res.Errors
		total.Conflicts = append(total.Conflicts, res.Conflicts...)
		total.Preview = append(total.Preview, res.Preview...)
	}
	rep.End(total, nil)
	return nil
}

func runOne(ctx context.Context, r RunSpec, rep *jobs.Reporter, start Starter) (Result, error) {
	res := Result{DryRun: r.DryRun, Conflicts: []string{}}
	logs, wait, err := start(ctx, r.Home, r.Args)
	if err != nil {
		return res, apierr.New(apierr.NotInstalled, "rclone cannot start: %v", err)
	}
	var lastErr, code, reason string
	missing := false
	warned := 0
	sc := bufio.NewScanner(logs)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var l logLine
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			l = logLine{Level: "error", Msg: strings.TrimSpace(sc.Text())}
		}
		l.Msg = ansiRe.ReplaceAllString(l.Msg, "")
		msg := firstWords(l.Msg)
		switch {
		case l.Stats != nil:
			s := l.Stats
			res.Transfers, res.Bytes, res.Deletes, res.Errors = s.Transfers, s.Bytes, s.Deletes, s.Errors
			pct := 0
			if s.TotalBytes > 0 {
				pct = int(s.Bytes * 100 / s.TotalBytes)
			} else if s.TotalChecks > 0 {
				pct = int(s.Checks * 100 / s.TotalChecks)
			}
			rep.Progress(min(pct, 99), fmt.Sprintf("%d of %d files, %d deleted", s.Transfers, s.TotalTransfers, s.Deletes))
			continue
		case r.DryRun && dryRe.MatchString(l.Msg):
			if len(res.Preview) < maxPreview && l.Object != "" {
				res.Preview = append(res.Preview, Change{Action: dryRe.FindStringSubmatch(l.Msg)[1], Path: l.Object})
			}
			continue
		case r.Mode == "bisync" && conflictRe.MatchString(l.Msg):
			if len(res.Conflicts) < maxPreview {
				res.Conflicts = append(res.Conflicts, strings.TrimSpace(conflictRe.FindStringSubmatch(l.Msg)[1]))
			}
			continue
		}
		before := code
		lower := strings.ToLower(l.Msg)
		missing = missing || strings.Contains(lower, "directory not found")
		switch {
		case strings.Contains(lower, "max delete") || strings.Contains(lower, "too many deletes") || strings.Contains(lower, "max-delete"):
			code = CodeMaxDelete
		case strings.Contains(lower, "--resync") || strings.Contains(lower, "must run --resync") || strings.Contains(lower, "cannot find prior"):
			code = CodeResync
		case strings.Contains(lower, "trust token expired") || strings.Contains(lower, "invalid_grant") || strings.Contains(lower, "reauth") ||
			strings.Contains(lower, "missing pcs cookies"):
			code = CodeAuth
		}
		if code != before {
			reason = msg // the line that explains the failure, not the generic "fatal error" after it
		}
		if l.Level == "error" || l.Level == "critical" {
			lastErr = msg
			if warned < maxWarn {
				rep.Warn(msg)
			}
			warned++
		}
	}
	if warned > maxWarn {
		rep.Warn(fmt.Sprintf("%d more errors are not listed", warned-maxWarn))
	}
	if err := wait(); err != nil {
		if missing && r.Empty != nil {
			return runOne(ctx, *r.Empty, rep, start)
		}
		if code == "" {
			code = apierr.ExecFailed
		}
		if reason != "" {
			lastErr = reason
		}
		if lastErr == "" {
			lastErr = err.Error()
		}
		return res, apierr.New(code, "%s", lastErr)
	}
	return res, nil
}

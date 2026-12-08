// SPDX-License-Identifier: AGPL-3.0-only

package ios

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
)

// progressRe reads the percentage of a backup line: "\r[=====   ]  42%". The tool prints no total count, so the
// percentage is the only progress it has.
var progressRe = regexp.MustCompile(`\]\s+(\d{1,3})%`)

// fileRe counts the files the device sent, when the tool names them.
var fileRe = regexp.MustCompile(`(?i)received (\d+) files`)

// RunJob is the body of an iOS job ("ananas-agent fs-job" for a kind with the KindPrefix): systemd has already
// started it as the service user. It runs idevicebackup2 in the dataset folder, turns its output into progress
// and warnings, and ends with the result or the error. A tool that exits 0 but printed an error line, or never
// printed "Backup Successful.", failed: the backend takes a snapshot of a successful job as a version.
func RunJob(ctx context.Context, env string, w io.Writer, start Starter) error {
	spec, err := jobs.DecodeSpec(env)
	if err != nil {
		return err
	}
	rep := &jobs.Reporter{W: w, Now: time.Now}
	var p backupParams
	if spec.Kind != Kind || json.Unmarshal(spec.Params, &p) != nil || !udidRe.MatchString(p.UDID) || !strings.HasPrefix(spec.Root, "/") {
		err := apierr.New(apierr.InvalidParams, "invalid job parameters")
		rep.End(nil, err)
		return err
	}
	args := []string{"-u", p.UDID, "backup"}
	if p.Full {
		args = append(args, "--full")
	}
	args = append(args, spec.Root)
	logs, wait, err := start(ctx, spec.Root, "idevicebackup2", args)
	if err != nil {
		err := apierr.New(apierr.ExecFailed, "idevicebackup2 cannot start: %v", err)
		rep.End(nil, err)
		return err
	}
	// The tool redraws its progress bar with a carriage return and no newline, once per block of every file: a
	// whole backup can be one "line" of many megabytes. Lines therefore end at "\r" or "\n", and whatever the
	// scanner cannot take is still read to the end, so the tool never blocks on a full pipe.
	sc := newLineScanner(logs)
	var lastErr string
	warned, files, ok := 0, 0, false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if m := progressRe.FindStringSubmatch(line); m != nil {
			pct, _ := strconv.Atoi(m[1])
			rep.Progress(min(pct, 99), "backup of the device")
			continue
		}
		if m := fileRe.FindStringSubmatch(line); m != nil {
			files, _ = strconv.Atoi(m[1])
			continue
		}
		if line == "Backup Successful." {
			ok = true
			continue
		}
		failed := errorLine(line)
		if failed || strings.HasPrefix(line, "Could not") { // "Could not remove ..." alone does not fail a backup
			// The tool ends a failed backup with "Backup Failed (Error Code N)."; the line before it says why
			// (as the restore does, restore.go), so a summary line replaces only another summary line.
			if failed && (lastErr == "" || !summaryLine(line)) {
				lastErr = line
			}
			if warned < maxWarn {
				rep.Warn(line)
			}
			warned++
		}
	}
	if sc.Err() != nil {
		_, _ = io.Copy(io.Discard, logs)
	}
	if warned > maxWarn {
		rep.Warn("more errors are not listed")
	}
	// Success needs all three: exit status 0, no error line, and the tool's own "Backup Successful." (it exits 0
	// after "Backup Failed (Error Code 0)." when the device's snapshot of the backup is not finished).
	if err := wait(); err != nil || lastErr != "" || !ok {
		msg := lastErr
		if msg == "" {
			msg = "the backup did not finish"
		}
		err := apierr.New(apierr.ExecFailed, "%s", msg)
		rep.End(nil, err)
		return err
	}
	mode := "incremental"
	if p.Full {
		mode = "full"
	}
	rep.End(map[string]any{"udid": p.UDID, "mode": mode, "files": files}, nil)
	return nil
}

// errorLine reports a line of idevicebackup2 that says the backup failed.
func errorLine(line string) bool {
	for _, p := range []string{"ERROR", "ErrorCode ", "Backup Failed", "Backup Aborted", "Error requesting"} {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return strings.Contains(line, "Received an error message from device")
}

// summaryLine reports the tool's last line of a failed backup, which carries only the error code.
func summaryLine(line string) bool {
	return strings.HasPrefix(line, "Backup Failed") || strings.HasPrefix(line, "Backup Aborted")
}

// newLineScanner reads the output of a tool in lines that end at a carriage return or a newline, up to 1 MiB
// each; the caller drains what it cannot take.
func newLineScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	sc.Split(scanCROrLF)
	return sc
}

// scanCROrLF is bufio.ScanLines with "\r" as a line end too.
func scanCROrLF(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

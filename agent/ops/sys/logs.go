// SPDX-License-Identifier: AGPL-3.0-only

package sys

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// ---- sys.logs.read ----

// LogUnits are the services whose journal the Logs app shows: the NAS engine and the agent, nothing else of the
// host. "kernel" is the kernel ring buffer, "audit" the agent's own audit log.
var LogUnits = map[string]string{
	"ananas-agent": "ananas-agent.service", "smbd": "smbd.service", "nmbd": "nmbd.service",
	"nfs-server": "nfs-server.service", "nut-monitor": "nut-monitor.service", "nut-server": "nut-server.service",
	"zfs-zed": "zfs-zed.service", "wsdd2": "wsdd2.service", "avahi-daemon": "avahi-daemon.service",
}

type logsParams struct {
	Source   string `json:"source"`
	Lines    int    `json:"lines"`
	Since    int64  `json:"since"`    // Unix seconds, 0 = no lower bound
	Priority *int   `json:"priority"` // journal: this priority and more urgent (0 emerg .. 7 debug)
}

// LogEntry is one line of a log, newest last.
type LogEntry struct {
	Time     time.Time       `json:"time"`
	Priority int             `json:"priority"`
	Unit     string          `json:"unit,omitempty"`
	Message  string          `json:"message"`
	Audit    json.RawMessage `json:"audit,omitempty"` // the audit record without its parameters
}

const maxLogLines = 2000

func (d Deps) logsRead(ctx context.Context, raw json.RawMessage) (any, error) {
	var p logsParams
	if err := json.Unmarshal(raw, &p); err != nil || p.Lines < 0 || p.Lines > maxLogLines || p.Since < 0 ||
		(p.Priority != nil && (*p.Priority < 0 || *p.Priority > 7)) {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	if p.Lines == 0 {
		p.Lines = 200
	}
	if p.Source == "audit" {
		return d.auditTail(p)
	}
	args := []string{"--no-pager", "-o", "json", "-n", strconv.Itoa(p.Lines)}
	if p.Source == "kernel" {
		args = append(args, "-k")
	} else if unit, ok := LogUnits[p.Source]; ok {
		args = append(args, "-u", unit)
	} else {
		return nil, apierr.New(apierr.InvalidParams, "unknown log source")
	}
	if p.Since > 0 {
		args = append(args, "--since", "@"+strconv.FormatInt(p.Since, 10))
	}
	if p.Priority != nil {
		args = append(args, "-p", strconv.Itoa(*p.Priority))
	}
	out, err := sysexec.Op(sysexec.WithTimeout(ctx, 30*time.Second), d.Sys.Exec, "journalctl", args...)
	if err != nil {
		return nil, err
	}
	entries := []LogEntry{}
	for _, line := range bytes.Split(out, []byte("\n")) {
		var j struct {
			Time     string          `json:"__REALTIME_TIMESTAMP"`
			Priority string          `json:"PRIORITY"`
			Unit     string          `json:"_SYSTEMD_UNIT"`
			Message  json.RawMessage `json:"MESSAGE"`
		}
		if len(line) == 0 || json.Unmarshal(line, &j) != nil {
			continue
		}
		us, _ := strconv.ParseInt(j.Time, 10, 64)
		pr, err := strconv.Atoi(j.Priority)
		if err != nil {
			pr = 6
		}
		entries = append(entries, LogEntry{Time: time.UnixMicro(us).UTC(), Priority: pr, Unit: clean(j.Unit), Message: journalMessage(j.Message)})
	}
	return map[string]any{"source": p.Source, "entries": entries}, nil
}

// journalMessage decodes MESSAGE, a string or (for binary content) an array of bytes, as printable text.
func journalMessage(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var b []byte
		var ints []int
		if json.Unmarshal(raw, &ints) == nil {
			for _, i := range ints {
				b = append(b, byte(i))
			}
		}
		s = string(b)
	}
	s = strings.ToValidUTF8(s, "?")
	s = strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > 4096 {
		s = s[:4096]
	}
	return s
}

// auditTail returns the last lines of the agent's audit log, without the parameters of the calls (they are
// never secret, but the Logs app needs who, what and the outcome).
func (d Deps) auditTail(p logsParams) (any, error) {
	entries := []LogEntry{}
	if d.AuditLog == "" {
		return map[string]any{"source": "audit", "entries": entries}, nil
	}
	f, err := d.Sys.Files.Open(strings.TrimPrefix(d.AuditLog, "/"))
	if err != nil {
		return nil, apierr.New(apierr.Internal, "cannot read the audit log")
	}
	defer f.Close()
	// Read at most the last 8 MiB: enough for the requested lines without loading a whole rotated week.
	var r io.Reader = f
	if st, err := f.Stat(); err == nil {
		if s, ok := f.(io.Seeker); ok && st.Size() > 8<<20 {
			_, _ = s.Seek(st.Size()-8<<20, io.SeekStart)
		}
	}
	var lines []string
	sc := bufio.NewScanner(io.LimitReader(r, 8<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > 4*maxLogLines {
			lines = lines[len(lines)-p.Lines:]
		}
	}
	for _, l := range lines {
		var rec map[string]json.RawMessage
		if json.Unmarshal([]byte(l), &rec) != nil {
			continue
		}
		delete(rec, "params")
		var at time.Time
		var tm string
		_ = json.Unmarshal(rec["time"], &tm)
		at, _ = time.Parse(time.RFC3339Nano, tm)
		if p.Since > 0 && at.Unix() < p.Since {
			continue
		}
		var op string
		var ok bool
		_ = json.Unmarshal(rec["op"], &op)
		_ = json.Unmarshal(rec["ok"], &ok)
		pr := 6
		if !ok {
			pr = 4
		}
		if p.Priority != nil && pr > *p.Priority {
			continue
		}
		slim, _ := json.Marshal(rec)
		entries = append(entries, LogEntry{Time: at.UTC(), Priority: pr, Unit: "ananas-agent", Message: clean(op), Audit: slim})
	}
	if len(entries) > p.Lines {
		entries = entries[len(entries)-p.Lines:]
	}
	return map[string]any{"source": "audit", "entries": entries}, nil
}

// SPDX-License-Identifier: AGPL-3.0-only

// Package audit writes the local audit trail of the agent: one JSON line per operation request, accepted or
// rejected. The file lives on the host, so the trail survives if the interface LXC is compromised or recreated.
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// maxInlineParams is the largest parameter document copied into the log; larger ones are recorded by hash.
const maxInlineParams = 4096

// Entry is one audit record.
type Entry struct {
	Time         string          `json:"time"`
	RequestID    string          `json:"request_id"`
	User         string          `json:"user"`
	Client       string          `json:"client"`
	Remote       string          `json:"remote,omitempty"`
	Op           string          `json:"op"`
	Params       json.RawMessage `json:"params,omitempty"`
	ParamsSHA256 string          `json:"params_sha256,omitempty"`
	OK           bool            `json:"ok"`
	ErrorCode    string          `json:"error_code,omitempty"`
	DurationMS   int64           `json:"duration_ms"`
}

// SetParams stores the parameters inline when they are small, valid JSON; otherwise only their SHA-256.
func (e *Entry) SetParams(raw []byte) {
	if len(raw) == 0 {
		return
	}
	if len(raw) <= maxInlineParams && json.Valid(raw) {
		e.Params = json.RawMessage(raw)
		return
	}
	sum := sha256.Sum256(raw)
	e.ParamsSHA256 = hex.EncodeToString(sum[:])
}

// Logger records audit entries.
type Logger interface {
	Log(Entry) error
}

// File appends entries to a file created with mode 0600.
type File struct {
	mu sync.Mutex
	f  *os.File
}

// Open opens (or creates) the audit file in append mode.
func Open(path string) (*File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &File{f: f}, nil
}

// Log implements Logger. Each entry is written with a single write call.
func (l *File) Log(e Entry) error {
	if e.Time == "" {
		e.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err = l.f.Write(line)
	return err
}

// Close closes the file.
func (l *File) Close() error { return l.f.Close() }

// Memory keeps entries in memory, for tests.
type Memory struct {
	mu      sync.Mutex
	entries []Entry
	Err     error // returned by Log when set
}

// Log implements Logger.
func (m *Memory) Log(e Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.entries = append(m.entries, e)
	return nil
}

// Entries returns a copy of the recorded entries.
func (m *Memory) Entries() []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Entry(nil), m.entries...)
}

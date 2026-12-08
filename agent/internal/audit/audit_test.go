// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func readLines(t *testing.T, path string) []Entry {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("line is not JSON: %q", sc.Text())
		}
		out = append(out, e)
	}
	return out
}

func TestFileAppendsOneJSONLinePerEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log", "audit.log")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	e := Entry{RequestID: "r1", User: "admin", Client: "ananas-api", Op: "zfs.dataset.list", OK: true}
	e.SetParams([]byte(`{"root":"testpool"}`))
	if err := l.Log(e); err != nil {
		t.Fatal(err)
	}
	l.Close()

	// Reopening must append, never truncate.
	l, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Log(Entry{RequestID: "r2", User: "admin", Op: "sys.info", ErrorCode: "invalid_params"}); err != nil {
		t.Fatal(err)
	}
	l.Close()

	got := readLines(t, path)
	if len(got) != 2 || got[0].RequestID != "r1" || got[1].RequestID != "r2" || got[0].Time == "" ||
		string(got[0].Params) != `{"root":"testpool"}` || got[1].OK || got[1].ErrorCode != "invalid_params" {
		t.Errorf("unexpected log: %+v", got)
	}
}

// Hostile text in a request must not be able to forge a second audit line.
func TestEntriesCannotInjectLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	e := Entry{RequestID: "r1\n{\"op\":\"forged\",\"ok\":true}", User: "eve\r\n", Op: "sys.info"}
	e.SetParams([]byte("{\"a\":\"line1\\nline2\"}"))
	if err := l.Log(e); err != nil {
		t.Fatal(err)
	}
	l.Close()
	raw, _ := os.ReadFile(path)
	if n := strings.Count(string(raw), "\n"); n != 1 {
		t.Errorf("log has %d lines, want 1:\n%s", n, raw)
	}
	if got := readLines(t, path); len(got) != 1 || got[0].Op != "sys.info" {
		t.Errorf("unexpected log: %+v", got)
	}
}

func TestSetParams(t *testing.T) {
	var e Entry
	e.SetParams(nil)
	if e.Params != nil || e.ParamsSHA256 != "" {
		t.Errorf("empty params recorded: %+v", e)
	}
	e = Entry{}
	e.SetParams([]byte(`{"x":"` + strings.Repeat("a", maxInlineParams) + `"}`))
	if e.Params != nil || len(e.ParamsSHA256) != 64 {
		t.Errorf("large params must be recorded by hash: %+v", e)
	}
	e = Entry{}
	e.SetParams([]byte(`{not json`))
	if e.Params != nil || len(e.ParamsSHA256) != 64 {
		t.Errorf("invalid JSON must be recorded by hash, or the line would be corrupt: %+v", e)
	}
}

func TestConcurrentWritesStayWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = l.Log(Entry{RequestID: "r", User: strings.Repeat("u", 500), Op: "sys.info", OK: true})
		}()
	}
	wg.Wait()
	l.Close()
	if got := readLines(t, path); len(got) != 50 {
		t.Errorf("lines = %d, want 50", len(got))
	}
}

func TestOpenFailsOnUnusablePath(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(blocker, "audit.log")); err == nil {
		t.Error("opened a log under a regular file")
	}
}

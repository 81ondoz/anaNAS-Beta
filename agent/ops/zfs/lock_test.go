// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

var lockNow = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

// lockBench is a dataset testpool/nas/docs with a child testpool/nas/docs/old; lock is the value zfs prints for both.
func lockBench(t *testing.T, lock string) (*optest.Harness, *sysexec.Fake) {
	t.Helper()
	fake := sysexec.NewFake().
		On("testpool/nas/docs\tfilesystem\ntestpool/nas/docs/old\tfilesystem\n", "zfs", treeArgs("testpool/nas/docs")...).
		On("testpool/nas\tfilesystem\n", "zfs", treeArgs("testpool/nas")...).
		On("testpool/nas/docs\t"+lock+"\n", "zfs", lockArgs("testpool/nas/docs")...).
		On("testpool/nas/docs\t"+lock+"\ntestpool/nas/docs/old\t"+lock+"\n", "zfs", lockArgs("testpool/nas/docs", "testpool/nas/docs/old")...)
	h := optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake}, Pools: validate.NewPools("testpool"),
		Now: func() time.Time { return lockNow }}))
	return h, fake
}

func noChange(t *testing.T, fake *sysexec.Fake) {
	t.Helper()
	for _, c := range fake.Calls() {
		if c.Name == "zfs" && len(c.Args) > 0 && (c.Args[0] == "destroy" || c.Args[0] == "rollback" || c.Args[0] == "set") {
			t.Fatalf("ran %v", c.Args)
		}
	}
}

// Before the lock date the agent itself refuses the destroy, the rollback and the destroy of any snapshot,
// for the dataset and, through inheritance, every dataset below it.
func TestLockRefusesDestroyRollbackAndSnapshotDestroy(t *testing.T) {
	for _, lock := range []string{"2027-01-01T00:00:00Z", "garbage written by hand"} {
		h, fake := lockBench(t, lock)
		h.Fail("zfs.dataset.destroy", `{"name":"testpool/nas/docs","confirm_name":"testpool/nas/docs","recursive":true}`, apierr.Locked)
		h.Fail("zfs.dataset.destroy", `{"name":"testpool/nas/docs","confirm_name":"testpool/nas/docs"}`, apierr.Locked)
		h.Fail("zfs.snapshot.rollback", `{"snapshot":"testpool/nas/docs@a","confirm_name":"testpool/nas/docs@a","destroy_newer":true}`, apierr.Locked)
		h.Fail("zfs.snapshot.destroy", `{"snapshot":"testpool/nas/docs@a","confirm_name":"testpool/nas/docs@a"}`, apierr.Locked)
		h.Fail("zfs.snapshot.destroy", `{"snapshot":"testpool/nas/docs@a","confirm_name":"testpool/nas/docs@a","recursive":true}`, apierr.Locked)
		noChange(t, fake)
	}
	// After the date everything works again.
	h, fake := lockBench(t, "2026-11-24T11:59:59Z")
	fake.On("", "zfs", "destroy", "testpool/nas/docs@a")
	fake.On("", "zfs", "rollback", "testpool/nas/docs@a")
	h.Call("zfs.snapshot.destroy", `{"snapshot":"testpool/nas/docs@a","confirm_name":"testpool/nas/docs@a"}`, nil)
	h.Call("zfs.snapshot.rollback", `{"snapshot":"testpool/nas/docs@a","confirm_name":"testpool/nas/docs@a"}`, nil)
}

func TestDatasetLockExtendOnly(t *testing.T) {
	h, fake := lockBench(t, "-")
	fake.On("", "zfs", "set", "ananas:lock-until=2027-06-01T00:00:00Z", "testpool/nas/docs")
	var res lockResult
	h.Call("zfs.dataset.lock", `{"dataset":"testpool/nas/docs","until":"2027-06-01T02:00:00+02:00"}`, &res)
	if res.LockUntil != "2027-06-01T00:00:00Z" || res.Dataset != "testpool/nas/docs" {
		t.Errorf("result %+v", res)
	}

	// The date in force (set or inherited) can only move later.
	h, fake = lockBench(t, "2027-06-01T00:00:00Z")
	h.Fail("zfs.dataset.lock", `{"dataset":"testpool/nas/docs","until":"2027-05-31T23:59:59Z"}`, apierr.InvalidParams)
	noChange(t, fake)
	fake.On("", "zfs", "set", "ananas:lock-until=2027-06-01T00:00:00Z", "testpool/nas/docs")
	h.Call("zfs.dataset.lock", `{"dataset":"testpool/nas/docs","until":"2027-06-01T00:00:00Z"}`, nil)
	fake.On("", "zfs", "set", "ananas:lock-until=2030-01-01T00:00:00Z", "testpool/nas/docs")
	h.Call("zfs.dataset.lock", `{"dataset":"testpool/nas/docs","until":"2030-01-01T00:00:00Z"}`, nil)

	// An unreadable value is treated as forever: nothing can be set below it.
	h, fake = lockBench(t, "not a date")
	h.Fail("zfs.dataset.lock", `{"dataset":"testpool/nas/docs","until":"2120-01-01T00:00:00Z"}`, apierr.InvalidParams)
	noChange(t, fake)
}

func TestDatasetLockRefusals(t *testing.T) {
	h, fake := lockBench(t, "-")
	for _, p := range []string{
		`{"dataset":"testpool/nas/docs","until":"2026-11-24T12:00:00Z"}`,  // not in the future
		`{"dataset":"testpool/nas/docs","until":"2127-01-01T00:00:00Z"}`,  // more than 100 years
		`{"dataset":"testpool/nas/docs","until":"tomorrow"}`,              // not RFC 3339
		`{"dataset":"testpool","until":"2027-01-01T00:00:00Z"}`,           // pool root
		`{"dataset":"testpool/nas/docs","until":"2027-01-01T00:00:00Z;"}`, // trailing junk
	} {
		h.Fail("zfs.dataset.lock", p, apierr.InvalidParams)
	}
	h.Fail("zfs.dataset.lock", `{"dataset":"other/x","until":"2027-01-01T00:00:00Z"}`, apierr.ForbiddenPool)
	for _, name := range optest.MaliciousNames {
		js, _ := json.Marshal(name)
		h.Fail("zfs.dataset.lock", `{"dataset":`+string(js)+`,"until":"2027-01-01T00:00:00Z"}`, apierr.InvalidParams, apierr.ForbiddenPool, apierr.NotFound)
	}
	noChange(t, fake)
}

func TestParseDiff(t *testing.T) {
	out := "M\t/\t/tank/docs/\n" +
		"M\tF\t/tank/docs/a\\0040b.txt\n" +
		"+\tF\t/tank/docs/a b.txt.locked\n" +
		"-\tF\t/tank/docs/gone\n" +
		"R\tF\t/tank/docs/x.doc\t/tank/docs/x.doc.crypt\n" +
		"-\tF\t/tank/docs/.recycle/alice/y\n" +
		"M\tF\t/tank/docs/!ananas-canary-do-not-touch.txt\n" +
		"+\t/\t/tank/docs/sub\n" +
		"-\t@\t/tank/docs/link\n" +
		"M\tF\t/tank/other/z\n"
	changes, truncated, err := ParseDiff([]byte(out), "/tank/docs")
	if err != nil || truncated {
		t.Fatal(err, truncated)
	}
	got := []string{}
	for _, c := range changes {
		got = append(got, c.Change+" "+c.Type+" "+c.Path+">"+c.NewPath)
	}
	want := "modified file a b.txt>|added file a b.txt.locked>|removed file gone>|renamed file x.doc>x.doc.crypt|" +
		"added directory sub>|removed link link>"
	if strings.Join(got, "|") != want {
		t.Errorf("changes\n%s\nwant\n%s", strings.Join(got, "|"), want)
	}
	for _, bad := range []string{"Q\tF\t/tank/docs/a\n", "M\tF\n", "R\tF\t/tank/docs/a\n", "M\tF\t/tank/docs/a\\09\n"} {
		if _, _, err := ParseDiff([]byte(bad), "/tank/docs"); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	var many strings.Builder
	for i := 0; i < DiffLimit+5; i++ {
		many.WriteString("M\tF\t/tank/docs/f\n")
	}
	if c, tr, _ := ParseDiff([]byte(many.String()), "/tank/docs"); len(c) != DiffLimit || !tr {
		t.Errorf("limit: %d %v", len(c), tr)
	}
}

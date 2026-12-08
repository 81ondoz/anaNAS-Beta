// SPDX-License-Identifier: AGPL-3.0-only

package fs

import (
	"context"
	iofs "io/fs"
	"testing"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/directory"
)

type fakeDir struct{}

func (fakeDir) Member(iofs.FS) bool                { return true }
func (fakeDir) SMB(iofs.FS) (directory.SMB, error) { return directory.SMB{}, nil }
func (fakeDir) LookupUser(_ context.Context, n string) (directory.Account, error) {
	switch n {
	case `ANATEST\alice`:
		return directory.Account{UID: 10001103, GID: 10000513, Groups: []int{10000513, 10001105, 0, 2005}}, nil
	case `ANATEST\admin`:
		return directory.Account{UID: 0, GID: 0}, nil
	}
	return directory.Account{}, apierr.New(apierr.NotFound, "no such account")
}
func (fakeDir) LookupGroup(context.Context, string) (int, error) {
	return 0, apierr.New(apierr.NotFound, "no")
}

// A directory account runs the child with its own IDs, only in the reserved range, never root, never an anaNAS group.
func TestDirectoryAccountRunsTheChildInTheReservedRange(t *testing.T) {
	h, calls := harness(t, "90 1 0:50 / /tank/team rw - zfs tank/team rw\n")
	t.Cleanup(func() { directory.Set(nil) })
	directory.Set(nil)
	h.Fail("fs.list", `{"account":"ANATEST\\alice","dataset":"tank/team","path":""}`, apierr.InvalidParams)
	directory.Set(fakeDir{})
	h.Call("fs.list", `{"account":"ANATEST\\alice","dataset":"tank/team","path":""}`, nil)
	if len(*calls) != 1 {
		t.Fatalf("spawn: %+v", *calls)
	}
	c := (*calls)[0].cred
	if c.UID != 10001103 || c.GID != 10000513 || len(c.Groups) != 2 || c.Groups[1] != 10001105 {
		t.Fatalf("cred: %+v", c)
	}
	h.Fail("fs.list", `{"account":"ANATEST\\admin","dataset":"tank/team","path":""}`, apierr.Forbidden)
	h.Fail("fs.list", `{"account":"ANATEST\\ghost","dataset":"tank/team","path":""}`, apierr.NotFound)
	h.Fail("fs.list", `{"account":"anatest\\alice","dataset":"tank/team","path":""}`, apierr.InvalidParams)
	if len(*calls) != 1 {
		t.Fatalf("a refused request reached the child: %+v", (*calls)[1:])
	}
}

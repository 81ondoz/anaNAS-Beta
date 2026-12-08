// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
)

type fake struct {
	member bool
	users  map[string]Account
	groups map[string]int
}

func (f fake) Member(fs.FS) bool      { return f.member }
func (f fake) SMB(fs.FS) (SMB, error) { return SMB{}, nil }
func (f fake) LookupUser(_ context.Context, n string) (Account, error) {
	if a, ok := f.users[n]; ok {
		return a, nil
	}
	return Account{}, apierr.New(apierr.NotFound, "no such account")
}
func (f fake) LookupGroup(_ context.Context, n string) (int, error) {
	if g, ok := f.groups[n]; ok {
		return g, nil
	}
	return 0, apierr.New(apierr.NotFound, "no such group")
}

func TestNames(t *testing.T) {
	for _, ok := range []string{`ANATEST\alice`, `ANATEST\Domain Users`, `AD-1\a.b_c-d`, `W\x`} {
		if !IsName(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range append([]string{"alice", `anatest\alice`, `ANATEST\`, `ANATEST\ alice`, `ANATEST\alice `,
		`ANATEST\a  b`, `ANATEST\a\b`, `ANATEST\a$`, `ANATEST\a"b`, `ANATEST\a,b`, `ANATEST\a%u`, `ANATEST\@g`,
		`TOOLONGWORKGROUPX\a`, "ANATEST\\a\nb"}, optest.MaliciousNames...) {
		if IsName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestLookupsStayInTheReservedRange(t *testing.T) {
	files := fstest.MapFS{}
	ctx := context.Background()
	t.Cleanup(func() { Set(nil) })
	Set(nil)
	if _, err := User(ctx, files, `ANATEST\alice`); apierr.From(err).Code != apierr.InvalidParams {
		t.Fatalf("no provider: %v", err)
	}
	Set(fake{member: true,
		users: map[string]Account{
			`ANATEST\alice`: {UID: 10001103, GID: 10000513, Groups: []int{10000513, 10001105, 0, 27, 2000, 19000001}},
			`ANATEST\root`:  {UID: 0, GID: 0},
			`ANATEST\local`: {UID: 2000, GID: 10000513},
		},
		groups: map[string]int{`ANATEST\nas-staff`: 10001105, `ANATEST\wheel`: 27},
	})
	a, err := User(ctx, files, `ANATEST\alice`)
	if err != nil || a.UID != 10001103 || len(a.Groups) != 3 || a.Groups[0] != 10000513 || a.Groups[1] != 10001105 ||
		a.Groups[2] != 19000001 {
		t.Fatalf("alice = %+v, %v (host and anaNAS groups must be dropped)", a, err)
	}
	for _, n := range []string{`ANATEST\root`, `ANATEST\local`} {
		if _, err := User(ctx, files, n); apierr.From(err).Code != apierr.Forbidden {
			t.Errorf("%s: %v", n, err)
		}
	}
	if g, err := Group(ctx, files, `ANATEST\nas-staff`); err != nil || g != 10001105 {
		t.Errorf("nas-staff = %d, %v", g, err)
	}
	if _, err := Group(ctx, files, `ANATEST\wheel`); apierr.From(err).Code != apierr.Forbidden {
		t.Errorf("wheel: %v", err)
	}
	for _, n := range optest.MaliciousNames {
		if _, err := User(ctx, files, n); err == nil {
			t.Errorf("%q resolved", n)
		}
	}
	Set(fake{member: false, users: map[string]Account{`ANATEST\alice`: {UID: 10001103, GID: 10000513}}})
	if _, err := User(ctx, files, `ANATEST\alice`); apierr.From(err).Code != apierr.InvalidParams {
		t.Errorf("not a member: %v", err)
	}
}

// The guard blocks names NamePattern refuses: Quotable is what can sit in quotes in "invalid users".
func TestQuotableNames(t *testing.T) {
	for _, ok := range []string{`ANATEST\alice`, `ANATEST\d'angelo`, `ANATEST\andré`, `ANATEST\pc01$`, `ANATEST\a  b`,
		`ANATEST\o;brien`, `ANATEST\x(1)`, `ANATEST\名前`, `W\a&b`} {
		if !Quotable(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	long := `ANATEST\` + strings.Repeat("é", 65)
	for _, bad := range append([]string{"alice", `anatest\alice`, `ANATEST\`, `ANATEST\ a`, `ANATEST\a `, `ANATEST\a"b`,
		`ANATEST\a\b`, `ANATEST\a%u`, `ANATEST\a,b`, `ANATEST\a|b`, "ANATEST\\a\nb", "ANATEST\\a\tb", "ANATEST\\a\x00b",
		"ANATEST\\a\xffb", "ANATEST\\a​b", long, `TOOLONGWORKGROUPX\a`, `\alice`}, optest.MaliciousNames...) {
		if Quotable(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	if wg, rest, ok := Split(`ANATEST\x;y`); !ok || wg != "ANATEST" || rest != "x;y" {
		t.Errorf("Split: %q %q %v", wg, rest, ok)
	}
}

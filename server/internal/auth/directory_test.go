// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"strings"
	"testing"
)

// DirectoryUsername never gives two accounts one name, stays a valid envelope user and
// never a local name.
func TestDirectoryUsernameIsOneToOne(t *testing.T) {
	envelope := func(s string) bool {
		if len(s) == 0 || len(s) > 64 {
			return false
		}
		for i, c := range []byte(s) {
			ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
			if i > 0 {
				ok = ok || c == '.' || c == '_' || c == '@' || c == '-'
			}
			if !ok {
				return false
			}
		}
		return true
	}
	long := strings.Repeat("x", 60)
	names := []string{`ANATEST\a b`, `ANATEST\a_b`, `ANATEST\a_20b`, `ANATEST\a.b`, `ANATEST\a-b`, `ANATEST\ab`,
		`ANATEST\` + long + "a", `ANATEST\` + long + "b", `ANATEST\` + long[:50] + " " + strings.Repeat("y", 13),
		`ANATEST\` + long[:50] + "_" + strings.Repeat("y", 13), `LONGWORKGROUP15\` + strings.Repeat("z_", 32), `OTHER\a b`}
	seen := map[string]string{}
	for _, n := range names {
		u := DirectoryUsername(n)
		if !envelope(u) || !strings.Contains(u, "@") || ValidUsername(u) {
			t.Errorf("%q: %q is no envelope user or is a local name", n, u)
		}
		if o, dup := seen[u]; dup {
			t.Errorf("%q and %q share %q", n, o, u)
		}
		seen[u] = n
	}
	for in, want := range map[string]string{`ANATEST\alice`: "alice@anatest", `ANATEST\Alice`: "alice@anatest",
		`ANATEST\a b`: "a_20b@anatest", `ANATEST\a_b`: "a_5fb@anatest", `ANATEST\Domain Users`: "domain_20users@anatest"} {
		if got := DirectoryUsername(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

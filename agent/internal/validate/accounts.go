// SPDX-License-Identifier: AGPL-3.0-only

package validate

import (
	"io/fs"
	"regexp"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// anaNAS manages only accounts in this UID/GID range: system accounts and the ones made by hand stay out of reach.
const (
	MinAccountID = 2000
	MaxAccountID = 59999
	// NASGroup is the primary group of every NAS user and the group of the files in a share.
	NASGroup = "ananas-users"
	// AccountPattern is the syntax of a user or group name: it cannot start with "-" or hold a separator.
	AccountPattern = `^[a-z][a-z0-9_-]{0,30}$`
)

var accountRe = regexp.MustCompile(AccountPattern)

// AccountName checks the syntax of a user or group name.
func AccountName(name string) error {
	if !accountRe.MatchString(name) {
		return apierr.New(apierr.InvalidParams, "invalid account name")
	}
	return nil
}

// AccountID looks a name up in "etc/passwd" or "etc/group" (both keep the id in the third field).
func AccountID(files fs.FS, file, name string) (id int, found bool) {
	data, err := fs.ReadFile(files, file)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 3 && f[0] == name {
			id, err := strconv.Atoi(f[2])
			return id, err == nil
		}
	}
	return 0, false
}

// Managed checks the name and requires an existing account in the anaNAS range. file is "etc/passwd" or "etc/group".
func Managed(files fs.FS, file, name string) error {
	if err := AccountName(name); err != nil {
		return err
	}
	id, found := AccountID(files, file, name)
	if !found {
		return apierr.New(apierr.NotFound, "no such account")
	}
	if id < MinAccountID || id > MaxAccountID {
		return apierr.New(apierr.Forbidden, "the account is not managed by anaNAS")
	}
	return recorded(files, file, name)
}

// IDFree checks that id is in the anaNAS range and that no entry of "etc/passwd" or "etc/group" uses it
// (the backend chooses the number, the host only confirms it is unused).
func IDFree(files fs.FS, file string, id int) error {
	if id < MinAccountID || id > MaxAccountID {
		return apierr.New(apierr.InvalidParams, "the id is outside the anaNAS range")
	}
	data, err := fs.ReadFile(files, file)
	if err != nil {
		return apierr.New(apierr.Internal, "cannot read the account database")
	}
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Split(line, ":"); len(f) >= 3 && f[2] == strconv.Itoa(id) {
			return apierr.New(apierr.AlreadyExists, "the id is already in use on the host")
		}
	}
	return nil
}

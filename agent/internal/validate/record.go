// SPDX-License-Identifier: AGPL-3.0-only

package validate

import (
	"encoding/json"
	"errors"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// RecordFile is the host-side record of the accounts anaNAS made (contract 1.11,). Only an
// account in it may be changed or deleted (an account made by hand in the anaNAS range stays out of reach), and
// HighUID and HighGID are the highest IDs ever made: they survive the loss of the backend's database, so an ID is
// never handed out twice (invariant 3) and a new database starts above them.
const RecordFile = "/etc/ananas/accounts.json"

// Record is the content of RecordFile.
type Record struct {
	Users   map[string]int `json:"users"`
	Groups  map[string]int `json:"groups"`
	HighUID int            `json:"high_uid"`
	HighGID int            `json:"high_gid"`
}

// RecordMu serialises the read-change-write of the record.
var RecordMu sync.Mutex

func recordPath() string { return strings.TrimPrefix(RecordFile, "/") }

// ReadRecord returns the record, and false when the file does not exist.
func ReadRecord(files fs.FS) (*Record, bool, error) {
	data, err := fs.ReadFile(files, recordPath())
	if errors.Is(err, fs.ErrNotExist) {
		return &Record{Users: map[string]int{}, Groups: map[string]int{}}, false, nil
	}
	if err != nil {
		return nil, false, apierr.New(apierr.Internal, "cannot read the record of the anaNAS accounts")
	}
	r := &Record{}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, false, apierr.New(apierr.Internal, "the record of the anaNAS accounts is damaged")
	}
	if r.Users == nil {
		r.Users = map[string]int{}
	}
	if r.Groups == nil {
		r.Groups = map[string]int{}
	}
	return r, true, nil
}

// Marshal renders the record for RecordFile.
func (r *Record) Marshal() []byte {
	data, _ := json.MarshalIndent(r, "", "  ")
	return append(data, '\n')
}

// Seed builds the record of a host upgraded from an agent that kept none (before 0.11): every user in the
// anaNAS range whose primary group is ananas-users, and every group in the range. A host installed by
// install.sh gets an empty record before the agent first starts, so nothing made by hand is taken in.
func Seed(files fs.FS) *Record {
	r := &Record{Users: map[string]int{}, Groups: map[string]int{}}
	nasGID, _ := AccountID(files, "etc/group", NASGroup)
	if data, err := fs.ReadFile(files, "etc/group"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Split(line, ":")
			if len(f) < 3 {
				continue
			}
			if id, err := strconv.Atoi(f[2]); err == nil && id >= MinAccountID && id <= MaxAccountID && AccountName(f[0]) == nil {
				r.Groups[f[0]] = id
				r.HighGID = max(r.HighGID, id)
			}
		}
	}
	if data, err := fs.ReadFile(files, "etc/passwd"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Split(line, ":")
			if len(f) < 4 {
				continue
			}
			id, err1 := strconv.Atoi(f[2])
			gid, err2 := strconv.Atoi(f[3])
			if err1 == nil && err2 == nil && id >= MinAccountID && id <= MaxAccountID && gid == nasGID && nasGID != 0 &&
				AccountName(f[0]) == nil {
				r.Users[f[0]] = id
				r.HighUID = max(r.HighUID, id)
			}
		}
	}
	return r
}

// Entry is one account of the record, for users.accounts.list.
type Entry struct {
	Name string
	ID   int
}

// Sorted lists a map of the record by name.
func Sorted(m map[string]int) []Entry {
	out := make([]Entry, 0, len(m))
	for n, id := range m {
		out = append(out, Entry{n, id})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// recorded refuses an account that the record does not list. A host without the file (only before the agent
// first started, or in tests) falls back to the range check alone.
func recorded(files fs.FS, file, name string) error {
	r, exists, err := ReadRecord(files)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	m := r.Users
	if file == "etc/group" {
		m = r.Groups
	}
	if _, ok := m[name]; !ok {
		return apierr.New(apierr.Forbidden, "the account was not made by anaNAS")
	}
	return nil
}

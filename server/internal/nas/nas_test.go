// SPDX-License-Identifier: AGPL-3.0-only

package nas

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/81ondoz/ananas/server/internal/store"
)

// The counters stay in 2000-59999: they never reach the range kept for domain accounts.
func TestNextIDStaysInRange(t *testing.T) {
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if id, err := NextID(ctx, db, "gid"); err != nil || id != MinID {
		t.Fatalf("first gid %d %v", id, err)
	}
	if _, err := db.Exec(`UPDATE id_counters SET next = ? WHERE kind = 'uid'`, MaxID); err != nil {
		t.Fatal(err)
	}
	if id, err := NextID(ctx, db, "uid"); err != nil || id != MaxID {
		t.Fatalf("last uid %d %v", id, err)
	}
	if _, err := NextID(ctx, db, "uid"); !errors.Is(err, ErrIDsExhausted) {
		t.Fatalf("past the range: %v", err)
	}
	if _, err := NextID(ctx, db, "pid"); !errors.Is(err, ErrIDsExhausted) {
		t.Fatalf("unknown counter: %v", err)
	}
	if MaxID >= DomainMin {
		t.Fatal("the local range overlaps the domain range")
	}
}

func TestCheckPrincipals(t *testing.T) {
	ok := []Principal{{"user", "local", "alice"}, {"group", "local", "family"}}
	if err := CheckPrincipals(ok, []Principal{{"user", "local", "bob"}}); err != nil {
		t.Error(err)
	}
	for _, bad := range [][]Principal{
		{{"user", "domain", "alice"}}, {{"user", "", "alice"}}, {{"machine", "local", "x"}},
		{{"user", "local", "alice"}, {"user", "local", "alice"}},
	} {
		if CheckPrincipals(bad) == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

// The two groups of a share are created lowest GID first, every time: the agent refuses a GID at or below its
// high mark, so the other order failed at random (a map's order) and the refusal was taken for "exists already".
func TestShareGroupsLowestGIDFirst(t *testing.T) {
	for _, s := range []Share{{Name: "Docs", Dataset: "tank/nas/docs", RWGID: 3024, ROGID: 3025}, {Name: "Old", Dataset: "tank/nas/old", RWGID: 3031, ROGID: 3030}} {
		for range 50 {
			var gids []int
			call := func(_ context.Context, op string, params any) (json.RawMessage, error) {
				if op == "users.group.create" {
					gids = append(gids, params.(map[string]any)["gid"].(int))
				}
				return json.RawMessage(`{}`), nil
			}
			if err := CreateShareGroups(context.Background(), call, s); err != nil {
				t.Fatal(err)
			}
			if len(gids) != 2 || gids[0] > gids[1] {
				t.Fatalf("%s: groups created in the order %v", s.Name, gids)
			}
		}
	}
}

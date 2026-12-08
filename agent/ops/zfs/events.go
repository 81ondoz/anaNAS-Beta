// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// ---- zfs.pool.events ----

// PoolEvent is one event of the ZFS event queue (zpool events): a device error, a state change (a disk
// removed or faulted), the end of a scrub or resilver. The queue is kept by the kernel module and starts again
// at each boot, so eid can go back to 1.
type PoolEvent struct {
	EID           uint64    `json:"eid"`
	Time          time.Time `json:"time"`
	Class         string    `json:"class"`
	Pool          string    `json:"pool"`
	VdevPath      string    `json:"vdev_path,omitempty"`
	VdevState     string    `json:"vdev_state,omitempty"`
	VdevLastState string    `json:"vdev_laststate,omitempty"`
}

const maxPoolEvents = 500

// noisy are classes written for every administrative command: not something a rule needs.
var noisy = []string{"sysevent.fs.zfs.history_event", "sysevent.fs.zfs.config_sync"}

func (d Deps) poolEvents(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		After uint64 `json:"after"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	out, err := d.run(ctx, "zpool", "events", "-H", "-v")
	if err != nil {
		return nil, err
	}
	events, last := ParseEvents(out, d.Pools.Names())
	res := []PoolEvent{}
	for _, e := range events {
		if e.EID > p.After {
			res = append(res, e)
		}
	}
	if len(res) > maxPoolEvents {
		res = res[len(res)-maxPoolEvents:]
	}
	return map[string]any{"events": res, "last_eid": last}, nil
}

// ParseEvents reads "zpool events -H -v": a line "<time> <class>" opens an event, indented "key = value" lines
// follow. Only events of the given pools are kept; last is the highest eid seen of any event.
func ParseEvents(out []byte, pools []string) (events []PoolEvent, last uint64) {
	var cur *PoolEvent
	flush := func() {
		if cur != nil && cur.Pool != "" && slices.Contains(pools, cur.Pool) && !slices.Contains(noisy, cur.Class) {
			events = append(events, *cur)
		}
		cur = nil
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			flush()
			cur = &PoolEvent{}
			if f := strings.Fields(line); len(f) > 0 {
				cur.Class = f[len(f)-1]
			}
			continue
		}
		if cur == nil {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		switch k {
		case "class":
			cur.Class = unquote(v)
		case "pool":
			cur.Pool = unquote(v)
		case "vdev_path":
			cur.VdevPath = unquote(v)
		case "vdev_state":
			cur.VdevState = unquote(v)
		case "vdev_laststate":
			cur.VdevLastState = unquote(v)
		case "eid":
			if n, err := strconv.ParseUint(strings.TrimPrefix(v, "0x"), 16, 64); err == nil {
				cur.EID = n
				last = max(last, n)
			}
		case "time":
			f := strings.Fields(v)
			if len(f) == 2 {
				s, err1 := strconv.ParseInt(strings.TrimPrefix(f[0], "0x"), 16, 64)
				ns, err2 := strconv.ParseInt(strings.TrimPrefix(f[1], "0x"), 16, 64)
				if err1 == nil && err2 == nil {
					cur.Time = time.Unix(s, ns).UTC()
				}
			}
		}
	}
	flush()
	return events, last
}

// unquote turns `"REMOVED" (0x3)` or `"tank"` into the bare string, printable and short.
func unquote(v string) string {
	if strings.HasPrefix(v, `"`) {
		if i := strings.Index(v[1:], `"`); i >= 0 {
			v = v[1 : i+1]
		}
	}
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
	if len(v) > 256 {
		v = v[:256]
	}
	return v
}

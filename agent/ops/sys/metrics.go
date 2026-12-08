// SPDX-License-Identifier: AGPL-3.0-only

package sys

import (
	"context"
	"encoding/json"
	"io/fs"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// ---- sys.metrics.stream ----

type metricsParams struct {
	IntervalMS int `json:"interval_ms"`
	Count      int `json:"count"`
}

type cpuSample struct {
	UsagePercent  float64 `json:"usage_percent"`
	IOWaitPercent float64 `json:"iowait_percent"`
}

type memSample struct {
	TotalBytes     uint64  `json:"total_bytes"`
	AvailableBytes uint64  `json:"available_bytes"`
	SwapTotalBytes uint64  `json:"swap_total_bytes"`
	SwapFreeBytes  uint64  `json:"swap_free_bytes"`
	ARCBytes       *uint64 `json:"arc_bytes"`
}

type netSample struct {
	Interface     string  `json:"interface"`
	RxBytes       uint64  `json:"rx_bytes"`
	TxBytes       uint64  `json:"tx_bytes"`
	RxBytesPerSec float64 `json:"rx_bytes_per_sec"`
	TxBytesPerSec float64 `json:"tx_bytes_per_sec"`
}

type poolSample struct {
	Name               string  `json:"name"`
	ReadBytes          uint64  `json:"read_bytes"`
	WrittenBytes       uint64  `json:"written_bytes"`
	ReadOps            uint64  `json:"read_ops"`
	WriteOps           uint64  `json:"write_ops"`
	ReadBytesPerSec    float64 `json:"read_bytes_per_sec"`
	WrittenBytesPerSec float64 `json:"written_bytes_per_sec"`
	ReadOpsPerSec      float64 `json:"read_ops_per_sec"`
	WriteOpsPerSec     float64 `json:"write_ops_per_sec"`
}

// Sample is one event of the metrics stream.
type Sample struct {
	Time       string       `json:"time"`
	IntervalMS int64        `json:"interval_ms"`
	CPU        cpuSample    `json:"cpu"`
	Load       [3]float64   `json:"load"`
	Memory     memSample    `json:"memory"`
	Network    []netSample  `json:"network"`
	Pools      []poolSample `json:"pools"`
}

// counters is a reading of the cumulative kernel counters at one instant.
type counters struct {
	at       time.Time
	cpuTotal uint64
	cpuIdle  uint64 // idle + iowait
	cpuIOW   uint64
	load     [3]float64
	mem      memSample
	net      map[string][2]uint64 // interface -> rx, tx bytes
	pools    map[string][4]uint64 // pool -> nread, nwritten, reads, writes
}

func (d Deps) metricsStream(ctx context.Context, raw json.RawMessage, emit func(any) error) error {
	p := metricsParams{IntervalMS: 2000}
	if err := json.Unmarshal(raw, &p); err != nil {
		return apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	if p.IntervalMS < 500 || p.IntervalMS > 60000 || p.Count < 0 {
		return apierr.New(apierr.InvalidParams, "interval_ms or count out of range")
	}
	interval := time.Duration(p.IntervalMS) * time.Millisecond

	prev, err := d.readCounters()
	if err != nil {
		return err
	}
	for sent := 0; p.Count == 0 || sent < p.Count; sent++ {
		if err := d.Sleep(ctx, interval); err != nil {
			return err
		}
		cur, err := d.readCounters()
		if err != nil {
			return err
		}
		if err := emit(diff(prev, cur)); err != nil {
			return err
		}
		prev = cur
	}
	return nil
}

func (d Deps) readCounters() (counters, error) {
	c := counters{at: d.Now(), net: map[string][2]uint64{}, pools: map[string][4]uint64{}}

	stat, err := d.read("proc/stat")
	if err != nil {
		return c, apierr.New(apierr.Internal, "cannot read /proc/stat")
	}
	for _, line := range strings.Split(stat, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != "cpu" {
			continue
		}
		// user nice system idle iowait irq softirq steal; guest times are already included in user and nice.
		for i, v := range f[1:] {
			if i >= 8 {
				break
			}
			n, _ := strconv.ParseUint(v, 10, 64)
			c.cpuTotal += n
			if i == 3 || i == 4 {
				c.cpuIdle += n
			}
			if i == 4 {
				c.cpuIOW = n
			}
		}
		break
	}

	if f := strings.Fields(d.readOpt("proc/loadavg")); len(f) >= 3 {
		for i := 0; i < 3; i++ {
			c.load[i], _ = strconv.ParseFloat(f[i], 64)
		}
	}

	mem := parseMemInfo(d.readOpt("proc/meminfo"))
	c.mem = memSample{
		TotalBytes:     mem["MemTotal"],
		AvailableBytes: mem["MemAvailable"],
		SwapTotalBytes: mem["SwapTotal"],
		SwapFreeBytes:  mem["SwapFree"],
	}
	if arc, ok := parseKstat(d.readOpt("proc/spl/kstat/zfs/arcstats"))["size"]; ok {
		c.mem.ARCBytes = &arc
	}

	for _, line := range strings.Split(d.readOpt("proc/net/dev"), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue // the two header lines
		}
		name = strings.TrimSpace(name)
		f := strings.Fields(rest)
		if name == "lo" || len(f) < 9 {
			continue
		}
		rx, _ := strconv.ParseUint(f[0], 10, 64)
		tx, _ := strconv.ParseUint(f[8], 10, 64)
		c.net[name] = [2]uint64{rx, tx}
	}

	for _, pool := range d.Pools.Names() {
		// The pool name comes from the validated configuration, so it is safe inside a glob pattern.
		files, _ := fs.Glob(d.Sys.Files, "proc/spl/kstat/zfs/"+pool+"/objset-*")
		var sum [4]uint64
		for _, file := range files {
			k := parseKstat(d.readOpt(file))
			sum[0] += k["nread"]
			sum[1] += k["nwritten"]
			sum[2] += k["reads"]
			sum[3] += k["writes"]
		}
		c.pools[pool] = sum
	}
	return c, nil
}

// parseKstat parses the "name type data" table of an SPL kstat file, keeping the numeric rows.
func parseKstat(s string) map[string]uint64 {
	out := map[string]uint64{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		if n, err := strconv.ParseUint(f[2], 10, 64); err == nil {
			out[f[0]] = n
		}
	}
	return out
}

// delta returns cur-prev, or 0 when a counter went backwards (interface re-created, pool re-imported).
func delta(prev, cur uint64) uint64 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

func diff(prev, cur counters) Sample {
	elapsed := cur.at.Sub(prev.at)
	secs := elapsed.Seconds()
	rate := func(p, c uint64) float64 {
		if secs <= 0 {
			return 0
		}
		return round1(float64(delta(p, c)) / secs)
	}
	s := Sample{
		Time:       cur.at.UTC().Format(time.RFC3339Nano),
		IntervalMS: max(elapsed.Milliseconds(), 0),
		Load:       cur.load,
		Memory:     cur.mem,
		Network:    []netSample{},
		Pools:      []poolSample{},
	}
	if total := delta(prev.cpuTotal, cur.cpuTotal); total > 0 {
		idle := min(delta(prev.cpuIdle, cur.cpuIdle), total)
		iow := min(delta(prev.cpuIOW, cur.cpuIOW), total)
		s.CPU.UsagePercent = round1(100 * float64(total-idle) / float64(total))
		s.CPU.IOWaitPercent = round1(100 * float64(iow) / float64(total))
	}
	for name, c := range cur.net {
		p, seen := prev.net[name]
		if !seen {
			p = c
		}
		s.Network = append(s.Network, netSample{
			Interface: name, RxBytes: c[0], TxBytes: c[1],
			RxBytesPerSec: rate(p[0], c[0]), TxBytesPerSec: rate(p[1], c[1]),
		})
	}
	sort.Slice(s.Network, func(i, j int) bool { return s.Network[i].Interface < s.Network[j].Interface })
	for name, c := range cur.pools {
		p, seen := prev.pools[name]
		if !seen {
			p = c
		}
		s.Pools = append(s.Pools, poolSample{
			Name: name, ReadBytes: c[0], WrittenBytes: c[1], ReadOps: c[2], WriteOps: c[3],
			ReadBytesPerSec: rate(p[0], c[0]), WrittenBytesPerSec: rate(p[1], c[1]),
			ReadOpsPerSec: rate(p[2], c[2]), WriteOpsPerSec: rate(p[3], c[3]),
		})
	}
	sort.Slice(s.Pools, func(i, j int) bool { return s.Pools[i].Name < s.Pools[j].Name })
	return s
}

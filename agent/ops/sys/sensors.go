// SPDX-License-Identifier: AGPL-3.0-only

package sys

import (
	"context"
	"encoding/json"
	"io/fs"
	"sort"
	"strconv"
	"strings"
)

// ---- sys.sensors ----

// Sensor is one temperature the kernel reports through hwmon (CPU package and cores, board, NVMe drives, and
// SATA drives when drivetemp is loaded).
type Sensor struct {
	Chip     string   `json:"chip"`
	Label    string   `json:"label"`
	Celsius  float64  `json:"celsius"`
	High     *float64 `json:"high,omitempty"`
	Critical *float64 `json:"critical,omitempty"`
}

const maxSensors = 256

func (d Deps) sensors(_ context.Context, _ json.RawMessage) (any, error) {
	out := []Sensor{}
	chips, _ := fs.ReadDir(d.Sys.Files, "sys/class/hwmon")
	for _, c := range chips {
		dir := "sys/class/hwmon/" + c.Name()
		chip := strings.TrimSpace(d.readOpt(dir + "/name"))
		files, _ := fs.ReadDir(d.Sys.Files, dir)
		for _, f := range files {
			base, ok := strings.CutSuffix(f.Name(), "_input")
			if !ok || !strings.HasPrefix(base, "temp") || len(out) >= maxSensors {
				continue
			}
			v, ok := milli(d.readOpt(dir + "/" + f.Name()))
			if !ok {
				continue
			}
			label := strings.TrimSpace(d.readOpt(dir + "/" + base + "_label"))
			if label == "" {
				label = base
			}
			s := Sensor{Chip: clean(chip), Label: clean(label), Celsius: v}
			if h, ok := milli(d.readOpt(dir + "/" + base + "_max")); ok {
				s.High = &h
			}
			if c, ok := milli(d.readOpt(dir + "/" + base + "_crit")); ok {
				s.Critical = &c
			}
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Chip != out[j].Chip {
			return out[i].Chip < out[j].Chip
		}
		return out[i].Label < out[j].Label
	})
	return map[string]any{"sensors": out}, nil
}

// milli reads a hwmon value in thousandths of a degree; readings outside -100..200 °C are a broken sensor.
func milli(s string) (float64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < -100000 || n > 200000 {
		return 0, false
	}
	return float64(n) / 1000, true
}

// clean keeps a name the kernel gives printable and short.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// SMART: the agent reads the attributes and starts self-tests of the whole disks it lists (zfs.disk.list),
// by their /dev/disk/by-id name only. The backend keeps the history and the schedule (on Proxmox VE it
// may also read SMART from the API; the self-test log and the tests need smartctl).

type diskParams struct {
	Disk string `json:"disk"`
	Type string `json:"type"`
}

// known returns the listed whole disk with this id, or not_found.
func (d Deps) known(ctx context.Context, id string) (diskInfo, error) {
	disks, err := d.disks(ctx)
	if err != nil {
		return diskInfo{}, err
	}
	i := slices.IndexFunc(disks, func(x diskInfo) bool { return x.ID == id })
	if i < 0 {
		return diskInfo{}, apierr.New(apierr.NotFound, "disk %s was not found", id)
	}
	return disks[i], nil
}

// SelfTest is the newest entry of the self-test log, and whether a test runs now.
type SelfTest struct {
	Running          bool   `json:"running"`
	RemainingPercent *int   `json:"remaining_percent,omitempty"`
	LastType         string `json:"last_type,omitempty"`
	LastStatus       string `json:"last_status,omitempty"`
	LastPassed       *bool  `json:"last_passed,omitempty"`
	LastHours        *int64 `json:"last_lifetime_hours,omitempty"`
}

// Smart is what the rules and the history need of one disk.
type Smart struct {
	Disk          string   `json:"disk"`
	Passed        *bool    `json:"passed"`
	TemperatureC  *int64   `json:"temperature_c,omitempty"`
	PowerOnHours  *int64   `json:"power_on_hours,omitempty"`
	Reallocated   *int64   `json:"reallocated_sectors,omitempty"`   // ATA 5
	Pending       *int64   `json:"pending_sectors,omitempty"`       // ATA 197
	Uncorrectable *int64   `json:"uncorrectable_sectors,omitempty"` // ATA 198
	CRCErrors     *int64   `json:"crc_errors,omitempty"`            // ATA 199
	MediaErrors   *int64   `json:"media_errors,omitempty"`          // NVMe
	PercentUsed   *int64   `json:"percentage_used,omitempty"`       // NVMe wear
	SpareLeft     *int64   `json:"available_spare,omitempty"`       // NVMe
	CritWarning   *int64   `json:"critical_warning,omitempty"`      // NVMe
	SelfTest      SelfTest `json:"self_test"`
}

type smartctlJSON struct {
	SmartStatus *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature *struct {
		Current *int64 `json:"current"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours *int64 `json:"hours"`
	} `json:"power_on_time"`
	ATAAttributes *struct {
		Table []struct {
			ID  int `json:"id"`
			Raw struct {
				Value int64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		CriticalWarning *int64 `json:"critical_warning"`
		AvailableSpare  *int64 `json:"available_spare"`
		PercentageUsed  *int64 `json:"percentage_used"`
		MediaErrors     *int64 `json:"media_errors"`
	} `json:"nvme_smart_health_information_log"`
	ATAData *struct {
		SelfTest *struct {
			Status *struct {
				Value            int  `json:"value"`
				RemainingPercent *int `json:"remaining_percent"`
			} `json:"status"`
		} `json:"self_test"`
	} `json:"ata_smart_data"`
	ATATestLog *struct {
		Standard *struct {
			Table []struct {
				Type struct {
					String string `json:"string"`
				} `json:"type"`
				Status struct {
					String string `json:"string"`
					Passed *bool  `json:"passed"`
				} `json:"status"`
				Hours *int64 `json:"lifetime_hours"`
			} `json:"table"`
		} `json:"standard"`
	} `json:"ata_smart_self_test_log"`
	NVMeTestLog *struct {
		Current *struct {
			Value int `json:"value"`
		} `json:"current_self_test_operation"`
		Completion *int `json:"current_self_test_completion_percent"`
		Table      []struct {
			Code struct {
				String string `json:"string"`
			} `json:"self_test_code"`
			Result struct {
				Value  int    `json:"value"`
				String string `json:"string"`
			} `json:"self_test_result"`
			Hours *int64 `json:"power_on_hours"`
		} `json:"table"`
	} `json:"nvme_self_test_log"`
}

// ParseSmart turns "smartctl -j -a" into Smart.
func ParseSmart(disk string, out []byte) (Smart, error) {
	var j smartctlJSON
	if err := json.Unmarshal(out, &j); err != nil {
		return Smart{}, apierr.New(apierr.ExecFailed, "smartctl returned invalid JSON")
	}
	s := Smart{Disk: disk}
	if j.SmartStatus != nil {
		s.Passed = &j.SmartStatus.Passed
	}
	if j.Temperature != nil {
		s.TemperatureC = j.Temperature.Current
	}
	if j.PowerOnTime != nil {
		s.PowerOnHours = j.PowerOnTime.Hours
	}
	if j.ATAAttributes != nil {
		for _, a := range j.ATAAttributes.Table {
			v := a.Raw.Value & 0xffffffff // the low 32 bits: some vendors pack more counters above
			switch a.ID {
			case 5:
				s.Reallocated = &v
			case 197:
				s.Pending = &v
			case 198:
				s.Uncorrectable = &v
			case 199:
				s.CRCErrors = &v
			}
		}
	}
	if n := j.NVMe; n != nil {
		s.MediaErrors, s.PercentUsed, s.SpareLeft, s.CritWarning = n.MediaErrors, n.PercentageUsed, n.AvailableSpare, n.CriticalWarning
	}
	if a := j.ATAData; a != nil && a.SelfTest != nil && a.SelfTest.Status != nil && a.SelfTest.Status.Value>>4 == 0xf {
		s.SelfTest.Running, s.SelfTest.RemainingPercent = true, a.SelfTest.Status.RemainingPercent
	}
	if l := j.ATATestLog; l != nil && l.Standard != nil && len(l.Standard.Table) > 0 {
		e := l.Standard.Table[0]
		s.SelfTest.LastType, s.SelfTest.LastStatus, s.SelfTest.LastPassed, s.SelfTest.LastHours = e.Type.String, e.Status.String, e.Status.Passed, e.Hours
	}
	if l := j.NVMeTestLog; l != nil {
		if l.Current != nil && l.Current.Value != 0 {
			s.SelfTest.Running = true
			if l.Completion != nil {
				left := 100 - *l.Completion
				s.SelfTest.RemainingPercent = &left
			}
		}
		if len(l.Table) > 0 {
			e := l.Table[0]
			ok := e.Result.Value == 0
			s.SelfTest.LastType, s.SelfTest.LastStatus, s.SelfTest.LastPassed, s.SelfTest.LastHours = e.Code.String, e.Result.String, &ok, e.Hours
		}
	}
	return s, nil
}

// smartctl reports problems of the disk in bits 2-7 of its exit status with a full answer; bits 0 and 1 mean
// it could not read the disk at all.
func (d Deps) smartctl(ctx context.Context, args ...string) ([]byte, error) {
	res, err := d.Sys.Exec.Run(sysexec.WithTimeout(ctx, time.Minute), "smartctl", args...)
	var ee *sysexec.ExitError
	switch {
	case err == nil:
		return res.Stdout, nil
	case errors.Is(err, sysexec.ErrNotInstalled):
		return nil, apierr.New(apierr.NotInstalled, "smartctl is not installed (package smartmontools)")
	case errors.As(err, &ee) && ee.ExitCode&3 == 0:
		return res.Stdout, ee
	default:
		return nil, apierr.New(apierr.ExecFailed, "smartctl cannot read the disk")
	}
}

func (d Deps) diskSmart(ctx context.Context, raw json.RawMessage) (any, error) {
	var p diskParams
	if err := json.Unmarshal(raw, &p); err != nil || p.Type != "" {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	if _, err := d.known(ctx, p.Disk); err != nil {
		return nil, err
	}
	out, err := d.smartctl(ctx, "-j", "-a", "/dev/disk/by-id/"+p.Disk)
	var ee *sysexec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return nil, err
	}
	return ParseSmart(p.Disk, out)
}

func (d Deps) diskSmartTest(ctx context.Context, raw json.RawMessage) (any, error) {
	var p diskParams
	if err := json.Unmarshal(raw, &p); err != nil || (p.Type != "short" && p.Type != "long") {
		return nil, apierr.New(apierr.InvalidParams, "the test type is short or long")
	}
	if _, err := d.known(ctx, p.Disk); err != nil {
		return nil, err
	}
	_, err := d.smartctl(ctx, "-t", p.Type, "/dev/disk/by-id/"+p.Disk)
	var ee *sysexec.ExitError
	if errors.As(err, &ee) && ee.ExitCode&4 != 0 {
		return nil, apierr.New(apierr.Busy, "the disk refused the test (one may be running)")
	} else if err != nil && !errors.As(err, &ee) {
		return nil, err
	}
	return map[string]any{"disk": p.Disk, "type": p.Type, "started": true}, nil
}

// ---- zfs.disk.spindown.apply ----

// SpindownHeader starts the generated udev rule file.
const SpindownHeader = "# Generated by anaNAS: changes are replaced. Set disk spindown in anaNAS (System).\n"

type spindownParams struct {
	Disks []struct {
		Disk    string `json:"disk"`
		Minutes int    `json:"minutes"`
	} `json:"disks"`
	Check bool `json:"check"`
}

// HdparmS converts minutes of idle time into the value of hdparm -S: 1-240 counts 5 seconds (up to 20 minutes),
// 241-251 counts half hours (up to 5.5 hours, rounded up). 0 turns spindown off.
func HdparmS(minutes int) int {
	if minutes <= 20 {
		return minutes * 12
	}
	return min(240+int(math.Ceil(float64(minutes)/30)), 251)
}

// RenderSpindown returns the rule file: one line per disk with a spindown time, matched by its by-id link.
func RenderSpindown(disks map[string]int) string {
	var b strings.Builder
	b.WriteString(SpindownHeader)
	ids := make([]string, 0, len(disks))
	for id := range disks {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if disks[id] == 0 {
			continue
		}
		link := "/dev/disk/by-id/" + id
		fmt.Fprintf(&b, "ACTION==\"add|change\", SUBSYSTEM==\"block\", ENV{DEVTYPE}==\"disk\", ENV{DEVLINKS}==\"*%s|*%s *\", RUN+=\"/usr/sbin/hdparm -S %d $devnode\"\n",
			link, link, HdparmS(disks[id]))
	}
	return b.String()
}

func (d Deps) spindownApply(ctx context.Context, raw json.RawMessage) (any, error) {
	var p spindownParams
	if err := json.Unmarshal(raw, &p); err != nil || len(p.Disks) > 64 {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	want := map[string]int{}
	for _, x := range p.Disks {
		if x.Minutes < 0 || x.Minutes > 330 {
			return nil, apierr.New(apierr.InvalidParams, "the spindown time is 0 (never) to 330 minutes")
		}
		if _, dup := want[x.Disk]; dup {
			return nil, apierr.New(apierr.InvalidParams, "disk %s is listed twice", x.Disk)
		}
		dk, err := d.known(ctx, x.Disk)
		if err != nil {
			return nil, err
		}
		// An SSD or NVMe drive does not spin: hdparm -S would at best do nothing.
		if !rotational(d, dk.Dev) {
			return nil, apierr.New(apierr.InvalidParams, "disk %s does not spin", x.Disk)
		}
		want[x.Disk] = x.Minutes
	}
	rules := RenderSpindown(want)
	cur, _ := sysexec.ReadFile(d.Sys.Files, strings.TrimPrefix(sysexec.SpindownRules, "/"), 1<<20)
	changed := []string{}
	if string(cur) != rules {
		changed = append(changed, sysexec.SpindownRules)
	}
	if p.Check {
		return map[string]any{"changed": changed}, nil
	}
	if err := d.Sys.Write.WriteFile(sysexec.SpindownRules, []byte(rules), 0o644); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot write the spindown rules")
	}
	_, _ = d.Sys.Exec.Run(ctx, "udevadm", "control", "--reload")
	for _, id := range slices.Sorted(maps.Keys(want)) {
		if _, err := sysexec.Op(ctx, d.Sys.Exec, "hdparm", "-S", fmt.Sprint(HdparmS(want[id])), "/dev/disk/by-id/"+id); err != nil {
			return nil, err
		}
	}
	return map[string]any{"changed": changed, "disks": len(want)}, nil
}

func rotational(d Deps, dev string) bool {
	b, err := sysexec.ReadFile(d.Sys.Files, "sys/block/"+strings.TrimPrefix(dev, "/dev/")+"/queue/rotational", 64)
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

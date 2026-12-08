#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Measures what anaNAS costs an installed host while idle, read-only (nothing is written on the host, no service is
# touched): for ananas-agent.service and ananas-mdns.service on the host and ananas-api.service in the container,
# the memory of the control group (MemoryCurrent), the resident and proportional memory of the main process
# (/proc/<pid>/smaps_rollup) and the CPU time of the control group sampled twice, as a percentage of one core; the
# memory and CPU of the whole container; the start time and the largest resident size of the short-lived agent
# commands (mountcheck, which Samba runs before every connection, an fs-child that is given no request and so does
# nothing, and one journal read as the guard does it); the binaries; and the size of the interface's assets, raw
# and compressed.
#
# Usage (Windows Git Bash, macOS or Linux, in the repository):
#   bash deploy/perf.sh [--seconds N] [--dataset NAME] [--runs N] [--note TEXT]
#     --seconds N     the time between the two CPU samples (default 300)
#     --dataset NAME  the dataset mountcheck is asked about (default: the first mounted ZFS file system)
#     --runs N        how many times each short-lived command is started (default 20)
#     --note TEXT     a line for the head of the report (for example "before" or "after")
# Prints the report and writes it to dist/perf-<date>-<time>.log.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

host=${PVE_SSH:-proxmox}
seconds=300 dataset="" runs=20 note=""
while [ $# -gt 0 ]; do
    case $1 in
        --seconds) seconds=$2; shift 2 ;;
        --dataset) dataset=$2; shift 2 ;;
        --runs) runs=$2; shift 2 ;;
        --note) note=$2; shift 2 ;;
        *) sed -n '2,19p' "$0"; exit 2 ;;
    esac
done
case $seconds$runs in *[!0-9]*) echo "--seconds and --runs take a number"; exit 2 ;; esac
case $dataset in *[!A-Za-z0-9_./:-]*) echo "--dataset is not a dataset name"; exit 2 ;; esac

mkdir -p dist
log=dist/perf-$(date +%Y%m%d-%H%M%S).log

remote() {
    ssh "$host" "sudo bash -s -- $seconds $runs $(printf %q "${dataset:--}")" <<'REMOTE'
set -u
# Everything runs in a function with no standard input: bash reads this script from it, and a command that read
# it too (pct exec) would swallow the rest.
main() {
seconds=$1 runs=$2 dataset=$3
agent=/opt/ananas/bin/ananas-agent
vmid=$(sed -n 's/^vmid=//p' /etc/ananas/container 2>/dev/null | head -1)
cg=/sys/fs/cgroup
kb() { awk -v f="$1" '$1 == f ":" {print $2}' "$2" 2>/dev/null; }
mib() { awk -v b="${1:-0}" 'BEGIN { printf "%.1f", b / 1048576 }'; }
kmib() { awk -v k="${1:-0}" 'BEGIN { printf "%.1f", k / 1024 }'; }
prop() { systemctl show "$1" -p "$2" --value 2>/dev/null; }
cprop() { pct exec "$vmid" -- systemctl show "$1" -p "$2" --value 2>/dev/null; }
num() { case ${1:-} in '' | *[!0-9]*) echo 0 ;; *) echo "$1" ;; esac; }

echo "host: $(uname -r), $(nproc) CPUs, $(awk '/MemTotal/ {printf "%.0f MiB", $2 / 1024}' /proc/meminfo)"
echo "agent: $($agent version 2>/dev/null)   container: ${vmid:-none}"
[ -n "$vmid" ] && echo "backend: $(pct exec "$vmid" -- /opt/ananas/bin/ananas-api version 2>/dev/null | head -1)"
echo

# ---- the first CPU sample
a1=$(num "$(prop ananas-agent.service CPUUsageNSec)")
m1=$(num "$(prop ananas-mdns.service CPUUsageNSec)")
j1=$(num "$(prop systemd-journald.service CPUUsageNSec)")
b1=0 c1=0
if [ -n "$vmid" ]; then
    b1=$(num "$(cprop ananas-api.service CPUUsageNSec)")
    c1=$(num "$(awk '$1 == "usage_usec" {print $2}' $cg/lxc/$vmid/cpu.stat 2>/dev/null)")
fi
t1=$(date +%s%N)
audit=/var/log/ananas/audit.log
l1=$(wc -l < $audit 2>/dev/null || echo 0)
s1=$(stat -c %s $audit 2>/dev/null || echo 0)

# ---- memory
printf '%-28s %10s %10s %10s %8s %6s\n' "service" "cgroup MiB" "RSS MiB" "PSS MiB" "swap MiB" "tasks"
row() { # NAME CGROUP-BYTES SMAPS-FILE-CONTENT TASKS
    local f=$3
    printf '%-28s %10s %10s %10s %8s %6s\n' "$1" "$(mib "$(num "$2")")" "$(kmib "$(kb Rss "$f")")" "$(kmib "$(kb Pss "$f")")" \
        "$(kmib "$(kb Swap "$f")")" "$4"
}
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
for u in ananas-agent.service ananas-mdns.service; do
    if [ "$(systemctl is-active "$u" 2>/dev/null)" != active ]; then
        printf '%-28s %s\n' "$u" "not running"
        continue
    fi
    pid=$(prop "$u" MainPID)
    cat "/proc/$pid/smaps_rollup" > "$tmp" 2>/dev/null || : > "$tmp"
    row "$u" "$(prop "$u" MemoryCurrent)" "$tmp" "$(prop "$u" TasksCurrent)"
done
if [ -n "$vmid" ]; then
    pid=$(cprop ananas-api.service MainPID)
    pct exec "$vmid" -- cat "/proc/$pid/smaps_rollup" > "$tmp" 2>/dev/null || : > "$tmp"
    row "ananas-api.service (LXC)" "$(cprop ananas-api.service MemoryCurrent)" "$tmp" "$(cprop ananas-api.service TasksCurrent)"
    echo
    s=$cg/lxc/$vmid/memory.stat
    printf 'container %s: memory %s MiB (anonymous %s, file cache %s, kernel %s), limit %s MiB, swap %s MiB, %s cores\n' "$vmid" \
        "$(mib "$(cat $cg/lxc/$vmid/memory.current 2>/dev/null)")" "$(mib "$(awk '$1 == "anon" {print $2}' $s)")" \
        "$(mib "$(awk '$1 == "file" {print $2}' $s)")" "$(mib "$(awk '$1 == "kernel" {print $2}' $s)")" \
        "$(pct config "$vmid" | awk '$1 == "memory:" {print $2}')" "$(mib "$(cat $cg/lxc/$vmid/memory.swap.current 2>/dev/null)")" \
        "$(pct config "$vmid" | awk '$1 == "cores:" {print $2}')"
    pct exec "$vmid" -- free -m | awk 'NR == 2 {printf "container %s: free(1) says used %s MiB, buffers and cache %s MiB, available %s MiB\n", v, $3, $6, $7}' v="$vmid"
fi
echo
echo "children of the agent now: $(($(wc -l < $cg/system.slice/ananas-agent.service/cgroup.procs 2>/dev/null || echo 1) - 1))"
echo "binaries: agent $(mib "$(stat -c %s $agent)") MiB$([ -n "$vmid" ] && echo ", backend $(mib "$(pct exec "$vmid" -- stat -c %s /opt/ananas/bin/ananas-api)") MiB")"
echo

# ---- short-lived commands
if [ "$dataset" = - ]; then
    dataset=$(zfs list -H -o name,mounted -t filesystem 2>/dev/null | awk '$2 == "yes" {print $1; exit}')
fi
if command -v python3 >/dev/null; then
    # The times are python's (the median and the worst of the starts); the size is GNU time's when it is there
    # (a child python forks starts as large as python itself, so its own figure has a floor of some 11 MiB).
    start() { # LABEL COMMAND...
        local label=$1 rss=-
        shift
        if [ -x /usr/bin/time ]; then
            env -i /usr/bin/time -f %M -o "$tmp" "$@" > /dev/null 2>&1
            rss=$(kmib "$(num "$(tail -n 1 "$tmp")")")
        fi
        python3 - "$runs" "$@" <<'PY' | awk -v l="$label" -v r="$rss" '{printf "%-44s %9s %9s %10s\n", l, $1, $2, r}'
import subprocess, sys, time
n, cmd, t = int(sys.argv[1]), sys.argv[2:], []
for _ in range(n):
    s = time.perf_counter()
    subprocess.run(cmd, env={}, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    t.append(time.perf_counter() - s)
t.sort()
print("%.1f %.1f" % (t[len(t) // 2] * 1000, t[-1] * 1000))
PY
    }
    printf '%-44s %9s %9s %10s\n' "command ($runs starts)" "median ms" "worst ms" "max RSS MiB"
    [ -n "$dataset" ] && start "ananas-agent mountcheck $dataset" "$agent" mountcheck "$dataset"
    start "ananas-agent fs-child (no request)" "$agent" fs-child
    start "ananas-agent version" "$agent" version
    start "journalctl, one read of the guard" journalctl -q --no-pager -o json --output-fields=MESSAGE -t smbd_audit "--since=@$(date +%s)"
    start "/bin/true (the floor)" /bin/true
else
    echo "short-lived commands: not measured (no python3 on the host)"
fi
echo

# ---- the second CPU sample
sleep "$seconds"
t2=$(date +%s%N)
a2=$(num "$(prop ananas-agent.service CPUUsageNSec)")
m2=$(num "$(prop ananas-mdns.service CPUUsageNSec)")
j2=$(num "$(prop systemd-journald.service CPUUsageNSec)")
pc() { awk -v d="$(($2 - $1))" -v w="$((t2 - t1))" -v k="${3:-1}" 'BEGIN { printf "%.3f", 100 * d * k / w }'; }
printf '%-28s %s\n' "CPU over $seconds s" "% of one core"
printf '%-28s %s\n' "ananas-agent.service" "$(pc "$a1" "$a2")"
printf '%-28s %s\n' "ananas-mdns.service" "$(pc "$m1" "$m2")"
if [ -n "$vmid" ]; then
    b2=$(num "$(cprop ananas-api.service CPUUsageNSec)")
    c2=$(num "$(awk '$1 == "usage_usec" {print $2}' $cg/lxc/$vmid/cpu.stat 2>/dev/null)")
    printf '%-28s %s\n' "ananas-api.service (LXC)" "$(pc "$b1" "$b2")"
    printf '%-28s %s\n' "container $vmid, everything" "$(pc "$c1" "$c2" 1000)"
fi
printf '%-28s %s\n' "systemd-journald (host)" "$(pc "$j1" "$j2")"
echo
l2=$(wc -l < $audit 2>/dev/null || echo 0)
s2=$(stat -c %s $audit 2>/dev/null || echo 0)
if [ "$l2" -ge "$l1" ]; then
    echo "agent audit log over $seconds s: $((l2 - l1)) lines, $((s2 - s1)) bytes (a day at this rate: $(((l2 - l1) * 86400 / seconds)) lines, $(mib $(((s2 - s1) * 86400 / seconds))) MiB)"
    tail -n "+$((l1 + 1))" $audit | grep -o '"op":"[^"]*"' | sort | uniq -c | sort -rn | head -12 | sed 's/"op"://; s/"//g'
else
    echo "agent audit log: rotated during the sample"
fi
}
main "$@" < /dev/null
REMOTE
}

assets() {
    if [ ! -d web/dist ]; then
        echo "interface assets: web/dist is not built"
        return
    fi
    node - web/dist <<'JS'
const fs = require("fs"), path = require("path"), zlib = require("zlib");
const root = process.argv[2], rows = [];
const walk = (d) => {
    for (const e of fs.readdirSync(d, { withFileTypes: true })) {
        const p = path.join(d, e.name);
        if (e.isDirectory()) walk(p);
        else if (!/\.(br|gz)$/.test(e.name)) {
            const b = fs.readFileSync(p), text = /\.(js|css|html|svg|json|txt|map|webmanifest)$/.test(e.name);
            rows.push({
                p: path.relative(root, p).replace(/\\/g, "/"), ext: path.extname(e.name) || "(none)", raw: b.length,
                gz: text ? zlib.gzipSync(b, { level: 9 }).length : b.length,
                br: text ? zlib.brotliCompressSync(b, { params: { [zlib.constants.BROTLI_PARAM_QUALITY]: 11 } }).length : b.length,
            });
        }
    }
};
walk(root);
const kb = (n) => (n / 1024).toFixed(1).padStart(9);
const line = (l, r) => console.log(l.padEnd(44) + kb(r.raw) + kb(r.gz) + kb(r.br));
const sum = (l) => l.reduce((a, r) => ({ raw: a.raw + r.raw, gz: a.gz + r.gz, br: a.br + r.br }), { raw: 0, gz: 0, br: 0 });
console.log("interface assets (KiB)".padEnd(44) + "raw".padStart(9) + "gzip".padStart(9) + "brotli".padStart(9));
for (const ext of [...new Set(rows.map((r) => r.ext))].sort()) {
    const l = rows.filter((r) => r.ext === ext);
    line(`${ext} (${l.length} files)`, sum(l));
}
line(`all (${rows.length} files)`, sum(rows));
console.log("the largest scripts and styles:");
for (const r of rows.filter((r) => /\.(js|css)$/.test(r.p)).sort((a, b) => b.raw - a.raw).slice(0, 8)) line("  " + r.p, r);
const index = fs.readFileSync(path.join(root, "index.html"), "utf8");
const first = rows.filter((r) => index.includes(r.p));
line(`named by index.html (${first.length} files)`, sum(first));
JS
}

{
    echo "anaNAS performance report, $(date -u +%Y-%m-%dT%H:%M:%SZ), commit $(git rev-parse --short HEAD)${note:+, $note}"
    remote
    echo
    assets
} | tee "$log"
echo
echo "written to $log"

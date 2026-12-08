# SPDX-License-Identifier: AGPL-3.0-only
# Shared helpers of the acceptance scripts (deploy/accept-*.sh), sourced, never run.
# Expects: $url (the instance), $host (ssh alias of the Proxmox host), $creds (dist/dev-credentials.env) and
# $work (a private temporary directory). No password is ever printed.

pass=0 fail=0
ok() { pass=$((pass + 1)); echo "PASS  $*"; }
ko() { fail=$((fail + 1)); echo "FAIL  $*"; }
check() { if [ "$1" = "$2" ]; then ok "$3"; else ko "$3 (got $1, want $2)"; fi; }
cred() { sed -n "s/^$1=//p" "$creds" | head -1; }
json() { node -e 'let d="";process.stdin.on("data",c=>d+=c).on("end",()=>{let v=JSON.parse(d);for(const k of process.argv[1].split("."))v=v?.[k];console.log(typeof v==="object"&&v!==null?JSON.stringify(v):v??"")})' "$1"; }
quote() { printf %s "$1" | node -e 'let d="";process.stdin.on("data",c=>d+=c).on("end",()=>console.log(JSON.stringify(d)))'; } # stdin: no secret in argv
hostsh() { ssh "$host" "sudo bash -c '$1'"; }

# api JAR METHOD PATH [JSON]: the body goes to $work/body, the status to $code.
api() {
    local jar=$work/$1 args=()
    [ -n "${4-}" ] && args=(-H "Content-Type: application/json" --data-binary @-)
    # The body travels on standard input: a password in it never reaches a command line (ps).
    code=$(printf %s "${4-}" | curl -sk -o "$work/body" -w '%{http_code}' -b "$jar" -c "$jar" -X "$2" \
        -H "X-CSRF-Token: $(cat "$jar.csrf" 2>/dev/null || true)" "${args[@]}" "$url/api/v1$3")
}
login() { # JAR USER PASSWORD
    api "$1" POST /auth/login "{\"username\":\"$2\",\"password\":$(quote "$3"),\"code\":\"\"}"
    [ "$code" = 200 ] || { echo "sign-in of $2 failed: HTTP $code"; exit 1; }
    json csrf_token < "$work/body" > "$work/$1.csrf"
}
newpass() { # NAME: a generated password appended to $creds once
    if [ -z "$(cred "$1")" ]; then
        echo "$1=$(openssl rand -base64 24 | tr -d '/+=' | cut -c1-24)" >> "$creds"
    fi
}
# waitjob JAR ID [SECONDS]: waits until the job is no longer queued or running; its body stays in $work/body
# and its state in $state.
waitjob() {
    state=""
    for _ in $(seq 1 "${3:-600}"); do
        api "$1" GET "/jobs/$2"
        state=$(json job.state < "$work/body")
        [ "$state" = running ] || [ "$state" = queued ] || return 0
        sleep 1
    done
}

# ---- test VMs and throw-away backends (accept-system.sh, accept-network.sh); they also expect $tmp, $port, $certs
vmip() { ssh -G "$1" | awk '$1 == "hostname" {print $2}'; }
qmstate() { ssh "$host" "sudo qm status $1" | awk '{print $2}'; }
# vmup ID SSH OTHER-ID: starts VM ID after shutting OTHER-ID down (never both at once), waits for ssh.
vmup() {
    if [ "$(qmstate "$3")" = running ]; then
        echo "      shutting VM $3 down first"
        ssh "$host" "sudo qm shutdown $3 --timeout 180"
    fi
    [ "$(qmstate "$1")" = running ] || ssh "$host" "sudo qm start $1"
    for _ in $(seq 1 60); do ssh -o ConnectTimeout=3 "$2" true 2>/dev/null && return 0; sleep 3; done
    echo "VM $1 does not answer on ssh"; exit 1
}
# since JAR ID: the notifications newer than item ID, as "type|message" lines.
since() {
    api "$1" GET "/notifications?limit=100"
    node -e 'const b=JSON.parse(require("fs").readFileSync(0,"utf8"));for(const i of b.items)if(i.id>+process.argv[1])console.log(i.type+"|"+i.message)' "$2" < "$work/body"
}
lastid() { api "$1" GET "/notifications?limit=1"; node -e 'const b=JSON.parse(require("fs").readFileSync(0,"utf8"));console.log(b.items[0]?.id??0)' < "$work/body"; }
# waitfor JAR ID REGEX SECONDS: waits for a notification newer than ID whose "type|message" matches; sets $took.
waitfor() {
    local t0=$SECONDS
    took=""
    while [ $((SECONDS - t0)) -le "$4" ]; do
        if since "$1" "$2" | grep -Eq "$3"; then took=$((SECONDS - t0)); return 0; fi
        sleep 5
    done
}

# agentpkg SSH SUDO: installs the current agent package on a test VM, made into a .deb there from the stage
# (dist/ananas-agent_<version>_amd64.stage.tar.gz, deploy/build-agent.sh); the previous binary is saved first.
agentpkg() {
    local want p=/var/tmp/ananas-pkg
    want=$(tr -d '[:space:]' < deploy/agent/VERSION)
    if [ "$(ssh "$1" '/opt/ananas/bin/ananas-agent version' | awk '{print $2}')" != "$want" ]; then
        ssh "$1" "$2 mkdir -p /root/ananas-backup && $2 cp -p /opt/ananas/bin/ananas-agent /root/ananas-backup/ananas-agent.\$(date +%Y%m%d-%H%M%S) && rm -rf $p && mkdir -p $p"
        ssh "$1" "cat > $p/stage.tar.gz" < "dist/ananas-agent_${want}_amd64.stage.tar.gz"
        ssh "$1" "cat > $p/pack-deb.sh" < deploy/pack-deb.sh
        ssh "$1" "cd $p && tar xzf stage.tar.gz && bash pack-deb.sh ananas-agent_${want}_amd64 . >/dev/null && $2 dpkg -i ananas-agent_${want}_amd64.deb >/dev/null; s=\$?; rm -rf $p; exit \$s"
    fi
    check "$(ssh "$1" "$2 ananas-agent selftest >/dev/null 2>&1 && /opt/ananas/bin/ananas-agent version" | awk '{print $2}')" "$want" "agent $want on $1, selftest passes"
}

# firstrun CRED TOKEN-COMMAND: waits for the backend at $url, completes its first run with the administrator
# f8admin (password CRED, generated once, no second factor) when needed, and signs it in as the jar "t".
firstrun() {
    local tok
    for _ in $(seq 1 30); do curl -sfk "$url/api/v1/health" >/dev/null && break; sleep 2; done
    newpass "$1"
    api t GET /setup/status
    if [ "$(json setup_needed < "$work/body")" = true ]; then
        tok=$($2)
        api t POST /setup/start "{\"setup_token\":$(quote "$tok"),\"username\":\"f8admin\",\"password\":$(quote "$(cred "$1")")}"
        [ "$code" = 200 ] || { echo "setup start: HTTP $code $(cat "$work/body")"; exit 1; }
        api t POST /setup/confirm "{\"setup_token\":$(quote "$tok"),\"without_totp\":true}"
        [ "$code" = 200 ] || { echo "setup confirm: HTTP $code $(cat "$work/body")"; exit 1; }
    fi
    login t f8admin "$(cred "$1")"
}

# throwaway SSH UNIT CRED: a backend with an empty database on that test VM, driving the VM's own agent; sets $url and
# signs f8admin (password CRED) in as the jar "t"; the transient unit UNIT runs it.
throwaway() {
    local s=$1 u=$2 ip
    ip=$(vmip "$s")
    tar -xzOf "dist/ananas-api_$(tr -d '[:space:]' < deploy/api/VERSION)_amd64.tar.gz" ./ananas-api |
        ssh "$s" "sudo mkdir -p -m 0700 $tmp/tls $tmp/data && sudo install -m 0755 /dev/stdin $tmp/ananas-api"
    for f in ca.crt ananas-api.crt ananas-api.key; do ssh "$s" "sudo install -m 0600 /dev/stdin $tmp/tls/$f" < "$certs/$f"; done
    printf 'listen: "%s:%s"\ndata_dir: %s/data\ntls:\n  names: ["%s"]\nagent:\n  url: "https://%s:8443"\n  ca_file: %s/tls/ca.crt\n  cert_file: %s/tls/ananas-api.crt\n  key_file: %s/tls/ananas-api.key\n' \
        "$ip" "$port" "$tmp" "$ip" "$ip" "$tmp" "$tmp" "$tmp" | ssh "$s" "sudo install -m 0600 /dev/stdin $tmp/api.yaml"
    # Always started again: the binary above may be a new version (the database is kept).
    ssh "$s" "sudo bash -c 'systemctl stop $u 2>/dev/null; systemctl reset-failed $u 2>/dev/null; systemd-run -q --unit=$u $tmp/ananas-api -config $tmp/api.yaml'"
    url=https://$ip:$port
    firstrun "$3" "ssh $s sudo cat $tmp/data/setup-token"
}

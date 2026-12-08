#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Creates the local anaNAS certificate authority and the certificates for mutual TLS between the backend
# (client) and ananas-agent (server).
# Runs on: any system with OpenSSL 3 (Linux, macOS, Windows Git Bash). It writes only inside OUTPUT_DIR.
#
# Usage: deploy/gen-certs.sh -o OUTPUT_DIR -s SAN[,SAN...] [-c CLIENT_CN] [-d DAYS]
#   -o  output directory (created if missing). An existing ca.key/ca.crt there is reused, so new
#       certificates stay valid for peers that already trust the CA.
#   -s  subject alternative names of the agent certificate: the address the backend connects to,
#       e.g. IP:10.255.255.1 or IP:10.255.255.1,DNS:pve-host.local
#   -c  common name of the client certificate (default ananas-api); it must be listed in
#       tls.allowed_clients of agent.yaml
#   -d  validity of the two leaf certificates in days (default 825); the CA lasts 10 years
#
# Result:
#   ca.crt, agent.crt, agent.key          -> host, /etc/ananas/tls/ (agent.key mode 0600)
#   ca.crt, CLIENT_CN.crt, CLIENT_CN.key  -> backend
#   ca.key                                -> keep offline; needed only to issue more certificates
set -euo pipefail
export MSYS_NO_PATHCONV=1 # Git Bash must not rewrite "/CN=..." into a Windows path

usage() { sed -n '2,18p' "$0"; exit 2; }

out="" sans="" client="ananas-api" days=825
while getopts "o:s:c:d:h" opt; do
    case "$opt" in
        o) out="$OPTARG" ;;
        s) sans="$OPTARG" ;;
        c) client="$OPTARG" ;;
        d) days="$OPTARG" ;;
        *) usage ;;
    esac
done
[ -n "$out" ] && [ -n "$sans" ] || usage

[[ "$client" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] || { echo "invalid client name: $client" >&2; exit 1; }
[ "$client" != "agent" ] && [ "$client" != "ca" ] || { echo "client name $client is reserved" >&2; exit 1; }
[[ "$days" =~ ^[1-9][0-9]{0,4}$ ]] || { echo "invalid days: $days" >&2; exit 1; }
IFS=',' read -r -a san_list <<< "$sans"
for san in "${san_list[@]}"; do
    [[ "$san" =~ ^(IP:[0-9A-Fa-f.:]+|DNS:[A-Za-z0-9.-]+)$ ]] || {
        echo "invalid SAN: $san (use IP:... or DNS:...)" >&2
        exit 1
    }
done

umask 077
mkdir -p "$out"
cd "$out" # relative paths from here on, so no path conversion is needed

newkey() { openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1" 2>/dev/null; }

if [ -f ca.key ] && [ -f ca.crt ]; then
    echo "reusing the existing CA in $out"
else
    newkey ca.key
    openssl req -x509 -new -key ca.key -sha256 -days 3650 -subj "/CN=anaNAS local CA" \
        -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
        -addext "keyUsage=critical,keyCertSign,cRLSign" -out ca.crt
    echo "created CA: ca.crt"
fi

issue() { # file name, common name, extended key usage, subjectAltName or ""
    local name="$1" cn="$2" eku="$3" san="$4"
    {
        echo "basicConstraints=critical,CA:FALSE"
        echo "keyUsage=critical,digitalSignature"
        echo "extendedKeyUsage=$eku"
        echo "subjectKeyIdentifier=hash"
        echo "authorityKeyIdentifier=keyid"
        [ -z "$san" ] || echo "subjectAltName=$san"
    } > "$name.ext"
    newkey "$name.key"
    openssl req -new -key "$name.key" -subj "/CN=$cn" -out "$name.csr"
    openssl x509 -req -in "$name.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -sha256 -days "$days" \
        -extfile "$name.ext" -out "$name.crt" 2>/dev/null
    rm -f "$name.csr" "$name.ext"
    openssl verify -CAfile ca.crt "$name.crt" >/dev/null
    echo "issued: $name.crt (CN=$cn, $days days)"
}

issue agent ananas-agent serverAuth "$sans"
issue "$client" "$client" clientAuth ""

chmod 600 ./*.key 2>/dev/null || true
chmod 644 ./*.crt 2>/dev/null || true
echo "done. Private keys are in $out: never commit them and never paste them anywhere."

#!/bin/bash
set -uo pipefail

if [ "$(id -u)" == "0" ]; then
    if [ -n "${AGENT_LOG_SYSLOG_ADDR:-}" ]; then
        exec sudo -H -u agent env "AGENT_LOG_SYSLOG_ADDR=${AGENT_LOG_SYSLOG_ADDR}" "$0" "$@"
    fi
    exec sudo -H -u agent "$0" "$@"
fi

AGENT_HOME="${AGENT_HOME:-/home/agent}"
LOG_FILE="${LOG_FILE:-${AGENT_HOME}/azp-agent.log}"
SYSLOG_ADDR="${AGENT_LOG_SYSLOG_ADDR:-}"
SKIP_POWEROFF="${AGENT_SKIP_POWEROFF:-}"
unset AGENT_LOG_SYSLOG_ADDR AGENT_SKIP_POWEROFF

LOG_FORWARDER_PID=""
flush_log_forwarder() {
    if [ -n "$LOG_FORWARDER_PID" ]; then
        exec >&- 2>&-
        wait "$LOG_FORWARDER_PID" 2>/dev/null || true
        LOG_FORWARDER_PID=""
    fi
}

if [ -n "$SYSLOG_ADDR" ] && command -v python3 >/dev/null 2>&1; then
    exec > >(python3 -u -c '
import datetime, signal, socket, struct, sys, time

signal.signal(signal.SIGPIPE, signal.SIG_IGN)

log_path = sys.argv[1]
addr_spec = sys.argv[2]
max_msg_bytes = 8192

def parse_addr(spec):
    spec = spec.strip()
    if not spec:
        return None, None
    if spec.startswith("["):
        end = spec.find("]")
        if end == -1 or end + 2 > len(spec) or spec[end + 1] != ":":
            return None, None
        host = spec[1:end]
        port_str = spec[end + 2:]
    else:
        idx = spec.rfind(":")
        if idx == -1:
            return None, None
        host = spec[:idx]
        port_str = spec[idx + 1:]
    try:
        port = int(port_str)
    except ValueError:
        return None, None
    if port < 1 or port > 65535:
        return None, None
    return host, port

def default_gateway_ipv4():
    best = None
    try:
        with open("/proc/net/route", "r") as f:
            next(f, None)
            for line in f:
                cols = line.split()
                if len(cols) < 8 or cols[1] != "00000000" or cols[7] != "00000000":
                    continue
                if (int(cols[3], 16) & 0x3) != 0x3:
                    continue
                metric = int(cols[6])
                gw = socket.inet_ntoa(struct.pack("=I", int(cols[2], 16)))
                if best is None or metric < best[0]:
                    best = (metric, gw)
    except Exception:
        return None
    return best[1] if best else None

host, port = parse_addr(addr_spec)
raw_host = socket.gethostname() or "-"
syslog_host = "".join(c for c in raw_host if 33 <= ord(c) <= 126)[:255] or "-"

sock = None
target = None
next_resolve = 0.0

def ensure_target():
    global sock, target, next_resolve
    if sock is not None and target is not None:
        return sock, target
    if port is None:
        return None, None
    now = time.monotonic()
    if now < next_resolve:
        return None, None
    try:
        if host == "":
            gw = default_gateway_ipv4()
            if not gw:
                next_resolve = now + 1.0
                return None, None
            s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
            s.setblocking(False)
            sock, target = s, (gw, port)
            return sock, target
        try:
            socket.inet_pton(socket.AF_INET, host)
            s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
            s.setblocking(False)
            sock, target = s, (host, port)
            return sock, target
        except OSError:
            pass
        try:
            socket.inet_pton(socket.AF_INET6, host)
            s = socket.socket(socket.AF_INET6, socket.SOCK_DGRAM)
            s.setblocking(False)
            sock, target = s, (host, port, 0, 0)
            return sock, target
        except OSError:
            pass
        infos = socket.getaddrinfo(host, port, 0, socket.SOCK_DGRAM)
        if not infos:
            next_resolve = now + 30.0
            return None, None
        fam, stype, proto, _, sa = infos[0]
        s = socket.socket(fam, stype, proto)
        s.setblocking(False)
        sock, target = s, sa
        return sock, target
    except Exception:
        next_resolve = now + 30.0
        return None, None

logf = None
try:
    try:
        logf = open(log_path, "ab", buffering=0)
    except OSError:
        logf = None
    stdin = sys.stdin.buffer
    while True:
        line = stdin.readline()
        if not line:
            break
        if logf is not None:
            try:
                logf.write(line)
            except OSError:
                pass
        try:
            s, t = ensure_target()
            if s is not None:
                msg = line.rstrip(b"\r\n").replace(b"\x00", b"").replace(b"\r", b"")
                text = msg[:max_msg_bytes].decode("utf-8", errors="replace")
                ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
                pkt = f"<14>1 {ts} {syslog_host} azp-agent - - - {text}".encode("utf-8")
                s.sendto(pkt, t)
        except Exception:
            pass
finally:
    if logf is not None:
        try:
            logf.close()
        except Exception:
            pass
    if sock is not None:
        try:
            sock.close()
        except Exception:
            pass
' "$LOG_FILE" "$SYSLOG_ADDR") 2>&1
    LOG_FORWARDER_PID=$!
    trap flush_log_forwarder EXIT
else
    exec >> "$LOG_FILE" 2>&1
fi

echo "uid=$(id -u)"
echo "gid=$(id -g)"
echo "groups=$(id -Gn)"

export HOME="${AGENT_HOME}"
cd "${HOME}" || exit 1

TOKEN_FILE="${HOME}/.token"
if [[ ! -f "$TOKEN_FILE" ]]; then
    echo "Token file not found"
    exit 1
fi

TOKEN=$(cat "$TOKEN_FILE")
rm -f "$TOKEN_FILE"

./config.sh --unattended \
    --auth "PAT" \
    --token "${TOKEN}" \
    --work _work \
    --replace \
    --acceptTeeEula \
    "$@" || { echo "config.sh failed"; exit 1; }

./run.sh --once

./config.sh remove --unattended --auth "PAT" --token "${TOKEN}"

flush_log_forwarder

if [ -n "$SKIP_POWEROFF" ]; then
    exit 0
fi

sudo poweroff -f

#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "${SCRIPT_DIR}/.." && pwd)

: "${GO_TRADER_BIN:?set GO_TRADER_BIN to a go-trader binary built with -tags pyintegration}"
skip() {
    if [[ "${ROBINHOOD_SESSION_SERVICE_FIXTURE_REQUIRE_RUN:-0}" == "1" ]]; then
        echo "FAIL: ROBINHOOD_SESSION_SERVICE_FIXTURE_REQUIRE_RUN=1 but this host cannot run the fixture: $*" >&2
        exit 1
    fi
    echo "SKIP: $*"
    exit 0
}
[[ "$(uname -s)" == "Linux" ]] || skip "Linux with systemd required"
[[ "$(id -u)" == "0" ]] || skip "root required"
[[ "$(ps -o comm= -p 1 2>/dev/null)" == "systemd" ]] || skip "systemd as PID 1 required"
command -v systemd-run >/dev/null 2>&1 || skip "systemd-run required"
command -v runuser >/dev/null 2>&1 || skip "runuser required"
[[ -n "${FIXTURE_UV:-}" && -x "${FIXTURE_UV}" ]] || skip "FIXTURE_UV must name a uv binary"
[[ ! -e /nonexistent ]] || skip "/nonexistent exists on this host, so the home-folder check would prove nothing"

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

PY_PIN=$(tr -d '[:space:]' < "$REPO_ROOT/.python-version") || fail "cannot read $REPO_ROOT/.python-version"
[[ "$PY_PIN" =~ ^3\.[0-9]+$ ]] || fail "$REPO_ROOT/.python-version holds '$PY_PIN', want <major>.<minor>"

ID="rhfixture-$$-$RANDOM"
USER_NAME="gt${ID//[^a-z0-9]/}"
USER_NAME="${USER_NAME:0:31}"
DEPLOY="/opt/go-trader-${ID}"
STATE="/var/lib/go-trader-${ID}"
UNIT="go-trader-${ID}.service"
SESSION="${STATE}/robinhood-session"
REQUESTS="${DEPLOY}/logs/requests.jsonl"
PYTHON_REQUESTS="${DEPLOY}/logs/python-requests.jsonl"
VENUE_PORT_FILE="${DEPLOY}/logs/venue-port"
VENUE_PID=""

cleanup() {
    systemctl stop "$UNIT" 2>/dev/null || true
    systemctl reset-failed "$UNIT" 2>/dev/null || true
    if [[ -n "$VENUE_PID" ]]; then
        kill "$VENUE_PID" 2>/dev/null || true
        wait "$VENUE_PID" 2>/dev/null || true
    fi
    rm -rf "$DEPLOY" "$STATE"
    userdel "$USER_NAME" 2>/dev/null || true
}
trap cleanup EXIT

useradd --system --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin "$USER_NAME"
mkdir -p "$DEPLOY/scheduler" "$DEPLOY/logs" "$STATE"
for item in platforms shared_scripts shared_tools shared_strategies backtest pyproject.toml uv.lock .python-version; do
    cp -R "$REPO_ROOT/$item" "$DEPLOY/"
done
cp "$GO_TRADER_BIN" "$DEPLOY/go-trader"
cat > "$DEPLOY/shared_scripts/check_price.py" <<'PYSTUB'
import json
import sys

if sys.argv[1:] == ["--probe-only"]:
    print(json.dumps({"contract": "price_batch_v1", "probe": True}))
else:
    print(json.dumps({symbol: 100.0 for symbol in sys.argv[1:]}))
PYSTUB

echo "== install the project's pinned Python $PY_PIN inside the deployment"
PY_DIR="$DEPLOY/python"
(cd / && UV_PYTHON_INSTALL_DIR="$PY_DIR" UV_PYTHON_BIN_DIR="$DEPLOY/python-bin" \
    "$FIXTURE_UV" python install "$PY_PIN") || fail "uv python install $PY_PIN into $PY_DIR failed"
PY3=$(cd / && UV_PYTHON_INSTALL_DIR="$PY_DIR" UV_PYTHON_PREFERENCE=only-managed UV_PYTHON_DOWNLOADS=never \
    "$FIXTURE_UV" python find "$PY_PIN") || fail "uv cannot find the managed Python $PY_PIN in $PY_DIR"
[[ "$(readlink -f "$PY3")" == "$PY_DIR"/* ]] || fail "the managed Python $PY3 resolves to $(readlink -f "$PY3"), outside $PY_DIR"
"$PY3" -c 'import sys; want = tuple(int(p) for p in sys.argv[1].split(".")); sys.exit(0 if sys.version_info[:2] == want else 1)' "$PY_PIN" || \
    fail "the managed Python $PY3 is not the project pin $PY_PIN"
"$PY3" --version

echo "== build the service virtualenv from the managed Python"
(cd "$DEPLOY" && UV_PROJECT_ENVIRONMENT="$DEPLOY/.venv" UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=never \
    UV_PYTHON_INSTALL_DIR="$PY_DIR" UV_PYTHON_PREFERENCE=only-managed \
    "$FIXTURE_UV" sync --frozen --no-dev --no-install-project --python "$PY3") || fail "uv sync for the service virtualenv failed"
[[ "$(readlink -f "$DEPLOY/.venv/bin/python3")" == "$PY_DIR"/* ]] || \
    fail "the service virtualenv runs $(readlink -f "$DEPLOY/.venv/bin/python3"), not the managed Python in $PY_DIR"

cat > "$DEPLOY/venue.py" <<'PYVENUE'
import json
import os
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

requests_path, port_path = sys.argv[1:]
PAGE = {"next": None, "results": []}
PAIR = {"id": "pair-btc", "asset_currency": {"code": "BTC"}, "quote_currency": {"code": "USD"}, "min_order_size": "0.000001",
        "min_order_quantity_increment": "0.00000001", "max_order_size": "20", "min_order_price_increment": "0.01"}
REPLIES = {
    ("POST", "/api.robinhood.com/oauth2/token/"): {"access_token": "fixture-access", "token_type": "Bearer", "refresh_token": "fixture-refresh"},
    ("GET", "/api.robinhood.com/positions/?nonzero=true"): PAGE,
    ("GET", "/api.robinhood.com/marketdata/forex/quotes/pair-btc/"): {"mark_price": "100.5", "ask_price": "101", "bid_price": "100"},
    ("GET", "/nummus.robinhood.com/currency_pairs/"): {"next": None, "results": [PAIR]},
    ("GET", "/nummus.robinhood.com/holdings/"): PAGE,
    ("GET", "/nummus.robinhood.com/accounts/"): {"next": None, "results": [{"id": "acct-1"}]},
}


def chart():
    last = int(time.time()) // 3600 * 3600
    times = [last - 3600 * (899 - i) for i in range(900)]
    close = [100.0 + ((i * 7) % 23) - 11 for i in range(900)]
    quote = {"open": close, "high": [c + 1 for c in close], "low": [c - 1 for c in close], "close": close, "volume": [1000] * 900}
    return {"chart": {"error": None, "result": [{"meta": {"exchangeTimezoneName": "UTC", "tradingPeriods": [[{"timezone": "UTC", "start": times[0], "end": last + 86400, "gmtoffset": 0}]]},
                                                 "timestamp": times, "indicators": {"quote": [quote]}}]}}


class Venue(BaseHTTPRequestHandler):
    def answer(self):
        length = int(self.headers.get("Content-Length") or 0)
        self.rfile.read(length)
        yahoo = self.path.startswith("/yahoo/")
        body = chart() if yahoo else REPLIES.get((self.command, self.path))
        with open(requests_path, "a") as f:
            f.write(json.dumps({"method": self.command, "path": self.path, "listed": body is not None}) + "\n")
        data = json.dumps(body or {}).encode()
        self.send_response(200 if body is not None else 501)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_POST = answer

    def log_message(self, *args):
        pass


server = ThreadingHTTPServer(("127.0.0.1", 0), Venue)
with open(port_path + ".tmp", "w") as f:
    f.write(str(server.server_address[1]))
os.replace(port_path + ".tmp", port_path)
server.serve_forever()
PYVENUE
cat > "$STATE/config.json" <<JSON
{
  "config_version": 20,
  "interval_seconds": 300,
  "db_file": "$STATE/state.db",
  "log_dir": "logs",
  "discord": {"enabled": false, "token": "", "channels": {}},
  "binanceus_client": {"reads": "python"},
  "strategies": [
    {"id": "rh-session-fixture", "type": "spot", "platform": "robinhood",
     "script": "shared_scripts/check_robinhood.py",
     "args": ["momentum_pro", "BTC", "1h", "--mode=live"],
     "capital": 100, "paused": true}
  ]
}
JSON
chown -R "$USER_NAME:$USER_NAME" "$DEPLOY" "$STATE"
chmod 755 "$DEPLOY"
runuser -u "$USER_NAME" -- "$DEPLOY/.venv/bin/python3" -c 'import sys; want = tuple(int(p) for p in sys.argv[1].split(".")); sys.exit(0 if sys.version_info[:2] == want else 1)' "$PY_PIN" || \
    fail "the service user cannot run the managed Python $PY_PIN through the service virtualenv"
runuser -u "$USER_NAME" -- "$DEPLOY/.venv/bin/python3" -c 'import robin_stocks, pyotp, pandas, yfinance' || fail "the service user cannot import the Robinhood dependencies"

echo "== start the simulated venue"
"$PY3" "$DEPLOY/venue.py" "$REQUESTS" "$VENUE_PORT_FILE" &
VENUE_PID=$!
for _ in $(seq 50); do
    [[ ! -s "$VENUE_PORT_FILE" ]] || break
    sleep 0.1
done
[[ -s "$VENUE_PORT_FILE" ]] || fail "the simulated venue did not start"
VENUE_URL="http://127.0.0.1:$(cat "$VENUE_PORT_FILE")"

run_unit() {
    systemd-run --wait --pipe --collect --quiet --unit "$UNIT" \
        --uid="$USER_NAME" --gid="$USER_NAME" \
        -p WorkingDirectory="$DEPLOY" \
        -p "StateDirectory=go-trader-${ID}" \
        -p ProtectSystem=strict \
        -p PrivateTmp=true \
        -p NoNewPrivileges=true \
        -p "ReadWritePaths=$DEPLOY/scheduler $DEPLOY/logs" \
        -E PYTHONDONTWRITEBYTECODE=1 \
        -E "PYTHONPATH=$DEPLOY/shared_scripts/testdata/robinhood_offline" \
        -E RH_OFFLINE_STUB_MODE=login_ok \
        -E "RH_OFFLINE_STUB_LOG=$PYTHON_REQUESTS" \
        -E "GO_TRADER_TEST_ROBINHOOD_URL=$VENUE_URL" \
        -E "GO_TRADER_TEST_YAHOO_URL=$VENUE_URL/yahoo" \
        -E ROBINHOOD_USERNAME=fixture-user \
        -E ROBINHOOD_PASSWORD=fixture-password \
        -E ROBINHOOD_TOTP_SECRET=JBSWY3DPEHPK3PXP \
        -E GO_TRADER_ALLOW_MISSING_STATE=1 \
        -- "$DEPLOY/go-trader" --config "$STATE/config.json" --once
}

token_posts() {
    if [[ ! -f "$REQUESTS" ]]; then
        echo 0
        return
    fi
    grep -c '"path": "/api.robinhood.com/oauth2/token/"' "$REQUESTS" || true
}

check_requests() {
    if grep '"listed": false' "$REQUESTS"; then
        fail "$1 sent a request that the simulated venue does not know"
    fi
    if grep '"path": "/nummus.robinhood.com/orders/' "$REQUESTS"; then
        fail "$1 sent an order request for a paused strategy"
    fi
    [[ ! -s "$PYTHON_REQUESTS" ]] || fail "$1: a Python child sent $(cat "$PYTHON_REQUESTS")"
}

echo "== first start under the sandbox (--once)"
first_log=$(run_unit 2>&1) && first_rc=0 || first_rc=$?
echo "$first_log" | tail -n 40
[[ "$first_rc" == "0" ]] || fail "first --once exited $first_rc"
[[ "$first_log" == *"[robinhood] session folder: $SESSION"* ]] || fail "startup did not report the session folder $SESSION"
[[ "$first_log" != *"Robinhood login failed"* ]] || fail "the live Robinhood login failed under the sandbox"
[[ "$(stat -c '%a %U' "$SESSION")" == "700 $USER_NAME" ]] || fail "session folder is $(stat -c '%a %U' "$SESSION"), want 700 $USER_NAME"
shopt -s nullglob
sessions=("$SESSION"/robinhood-*.session.json)
pickles=("$SESSION"/*.pickle)
shopt -u nullglob
[[ "${#sessions[@]}" == "1" ]] || fail "want one stored session in $SESSION, found ${#sessions[@]}"
[[ "$(stat -c '%a %U' "${sessions[0]}")" == "600 $USER_NAME" ]] || fail "stored session is $(stat -c '%a %U' "${sessions[0]}"), want 600 $USER_NAME"
[[ "${#pickles[@]}" == "0" ]] || fail "the service created ${pickles[*]}"
[[ ! -e /nonexistent ]] || fail "the service created /nonexistent"
first_posts=$(token_posts)
[[ "$first_posts" == "1" ]] || fail "the first start sent $first_posts password logins, want 1"
check_requests "the first start"
ls -la "$SESSION"

echo "== second start reuses the stored session"
mv "$REQUESTS" "$REQUESTS.first"
second_log=$(run_unit 2>&1) && second_rc=0 || second_rc=$?
echo "$second_log" | tail -n 20
[[ "$second_rc" == "0" ]] || fail "second --once exited $second_rc"
[[ "$second_log" != *"Robinhood login failed"* ]] || fail "the second live Robinhood login failed"
second_posts=$(token_posts)
[[ "$second_posts" == "0" ]] || fail "the second start sent $second_posts password logins, want 0"
session_checks=$(grep -c '"path": "/api.robinhood.com/positions/?nonzero=true"' "$REQUESTS" || true)
[[ "$session_checks" == "1" ]] || fail "the second start checked the stored session $session_checks times, want 1"
check_requests "the second start"
[[ ! -e /nonexistent ]] || fail "the service created /nonexistent"

attempts=$("$PY3" -c 'import sqlite3, sys; print(sqlite3.connect(sys.argv[1]).execute("SELECT COUNT(*) FROM robinhood_order_attempts").fetchone()[0])' "$STATE/state.db")
[[ "$attempts" == "0" ]] || fail "robinhood_order_attempts has $attempts rows, want 0 for a paused strategy"

echo "OK: robinhood session service fixture passed (state-directory session, owner-only modes, no home writes, reuse on second start)"

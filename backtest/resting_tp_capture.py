#!/usr/bin/env python3

import argparse
import hashlib
import json
import os
import sys
import time
import urllib.error
import urllib.request

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

sys.path.append(os.path.join(os.path.dirname(_HERE), "shared_tools"))

import hl_request_channel
import ledger_export_contract as contract

hl_request_channel.install()

INFO_URL = "https://api.hyperliquid.xyz/info"
SCHEMA = "go-trader.resting-tp-capture"
SCHEMA_VERSION = 2
ALLOWED_TYPES = frozenset({
    "userFillsByTime",
    "orderStatus",
    "historicalOrders",
    "recentTrades",
    "candleSnapshot",
})
PAGE_CAP = 200
FILL_PAGE_MAX = 2000
HISTORICAL_ORDERS_MAX = 2000
DEFAULT_TIMEOUT_S = 20.0
DEFAULT_RETRIES = 3
CANDLE_HISTORY_BARS = 5000
BASIS_PROBE_MAX_BARS = 3
BASIS_POLL_MIN_S = 1.0
BASIS_POLL_MAX_S = 10.0
DEFAULT_BASIS_POLL_S = 2.0
BASIS_SETTLE_MAX_MS = 120_000
INTERVAL_MS = {
    "1m": 60_000,
    "5m": 300_000,
    "15m": 900_000,
    "30m": 1_800_000,
    "1h": 3_600_000,
    "4h": 14_400_000,
    "1d": 86_400_000,
}


class CaptureError(Exception):
    pass


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def canonical(obj) -> str:
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=True)


def post_info(payload, timeout, retries, opener=None):
    if not isinstance(payload, dict) or payload.get("type") not in ALLOWED_TYPES:
        raise CaptureError(
            f"request type {payload.get('type') if isinstance(payload, dict) else None!r} "
            "is not allowlisted"
        )
    if timeout <= 0:
        raise CaptureError("timeout must be positive")
    if retries < 1:
        raise CaptureError("retries must be at least 1")
    body = canonical(payload).encode("utf-8")
    open_fn = opener if opener is not None else urllib.request.urlopen
    last = None
    for attempt in range(1, retries + 1):
        req = urllib.request.Request(
            INFO_URL, data=body, headers={"Content-Type": "application/json"})
        try:
            with open_fn(req, timeout=timeout) as resp:
                status = getattr(resp, "status", None) or resp.getcode()
                raw = resp.read()
            return attempt, int(status), raw
        except urllib.error.HTTPError as exc:
            raw = exc.read() if exc.fp is not None else b""
            last = (attempt, int(exc.code), raw, str(exc))
            if attempt == retries:
                return attempt, int(exc.code), raw
            time.sleep(min(2 * attempt, 8))
        except Exception as exc:
            last = (attempt, 0, b"", str(exc))
            if attempt == retries:
                raise CaptureError(
                    f"{payload['type']} failed after {retries} attempts: {exc}") from exc
            time.sleep(min(2 * attempt, 8))
    raise CaptureError(f"{payload['type']} failed: {last}")


def _evidence_value(node):
    if isinstance(node, dict) and node.get("status") == "available":
        return node.get("value")
    return None


def read_export_targets(path: str):
    with open(path) as fh:
        doc = json.load(fh)
    try:
        contract.check_version(doc, path)
        contract.require_capture(doc, path)
    except contract.ExportContractError as exc:
        raise CaptureError(str(exc)) from exc
    oids = []
    coins = []
    seen_oid = set()
    seen_coin = set()
    for event in doc.get("events") or []:
        if not isinstance(event, dict):
            continue
        symbol = _evidence_value(event.get("symbol"))
        if isinstance(symbol, str) and symbol.strip():
            coin = symbol.split("/")[0].strip()
            if coin and coin not in seen_coin:
                seen_coin.add(coin)
                coins.append(coin)
        raw_tps = _evidence_value(event.get("tp_oids_json"))
        if isinstance(raw_tps, str) and raw_tps.strip():
            try:
                parsed = json.loads(raw_tps)
            except json.JSONDecodeError as exc:
                raise CaptureError(f"tp_oids_json is not json: {raw_tps!r}") from exc
            if isinstance(parsed, list):
                for item in parsed:
                    try:
                        oid = int(item)
                    except (TypeError, ValueError) as exc:
                        raise CaptureError(f"tp oid is not an integer: {item!r}") from exc
                    if oid > 0 and oid not in seen_oid:
                        seen_oid.add(oid)
                        oids.append(oid)
        raw_stop = _evidence_value(event.get("stop_loss_oid"))
        if isinstance(raw_stop, str) and raw_stop.strip():
            try:
                oid = int(raw_stop)
            except (TypeError, ValueError) as exc:
                raise CaptureError(f"stop oid is not an integer: {raw_stop!r}") from exc
            if oid > 0 and oid not in seen_oid:
                seen_oid.add(oid)
                oids.append(oid)
    return oids, coins


def _redact(payload):
    out = dict(payload)
    if "user" in out:
        out["user"] = "redacted"
    return out


def _prepare_out(path: str, repo_root: str):
    out = os.path.abspath(path)
    root = os.path.abspath(repo_root)
    if out == root or out.startswith(root + os.sep):
        raise CaptureError("out directory must be outside the repository")
    if os.path.exists(out):
        if not os.path.isdir(out):
            raise CaptureError("out path exists and is not a directory")
        if any(os.scandir(out)):
            raise CaptureError("out directory exists and is not empty")
    else:
        os.makedirs(out)
    os.makedirs(os.path.join(out, "responses"), exist_ok=True)
    return out


def _fill_time(row):
    if isinstance(row, dict) and row.get("time") is not None:
        return int(row["time"])
    return None


def _fill_identity(row):
    if not isinstance(row, dict):
        return None
    tid = row.get("tid")
    if tid is not None:
        return ("tid", str(tid))
    return ("row", row.get("time"), row.get("oid"), row.get("sz"), row.get("px"))


def _incomplete(pages, cursor, end_ms, failure, status_pages=0):
    observed = max((len(page) for page in pages), default=0)
    count = len(pages) + status_pages
    return {
        "complete": False,
        "pages": count,
        "observed_page_maximum": observed,
        "uncovered_from_ms": cursor,
        "uncovered_to_ms": int(end_ms),
        "failure": failure,
    }


def _parse_json(raw):
    if not raw:
        return None
    try:
        return json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise CaptureError("info response was not json") from exc


def _page_user_fills(address, since_ms, end_ms, timeout, retries, record, opener=None, page_max_rows=FILL_PAGE_MAX):
    cursor = int(since_ms)
    pages = []
    seen = set()
    while len(pages) < PAGE_CAP:
        payload = {
            "type": "userFillsByTime",
            "user": address,
            "startTime": cursor,
            "endTime": int(end_ms),
        }
        attempt, status, raw = post_info(payload, timeout, retries, opener=opener)
        record(payload, attempt, status, raw)
        try:
            parsed = _parse_json(raw)
        except CaptureError:
            return _incomplete(pages, cursor, end_ms, "response was not json", status_pages=1)
        if status != 200 or not isinstance(parsed, list):
            return _incomplete(pages, cursor, end_ms, f"status {status}", status_pages=1)
        pages.append(parsed)
        if not parsed:
            cursor = int(end_ms) + 1
            break
        times = [stamp for stamp in (_fill_time(row) for row in parsed) if stamp is not None]
        if not times:
            return _incomplete(pages, cursor, end_ms, "page has no fill time")
        if len(parsed) >= page_max_rows and len(set(times)) == 1:
            return _incomplete(pages, cursor, end_ms, "full page shares one timestamp")
        page_max = max(times)
        if page_max < cursor:
            return _incomplete(pages, cursor, end_ms, "fill cursor moved backward")
        fresh = 0
        for row in parsed:
            key = _fill_identity(row)
            if key is None or key in seen:
                continue
            seen.add(key)
            fresh += 1
        if page_max == cursor:
            cursor = int(end_ms) + 1
            break
        if fresh == 0:
            return _incomplete(pages, cursor, end_ms, "fill page repeated")
        cursor = page_max
    observed = max((len(page) for page in pages), default=0)
    hit_cap = len(pages) >= PAGE_CAP and cursor <= int(end_ms)
    complete = (not hit_cap) and cursor > int(end_ms)
    return {
        "complete": complete,
        "pages": len(pages),
        "observed_page_maximum": observed,
        "uncovered_from_ms": None if complete else cursor,
        "uncovered_to_ms": None if complete else int(end_ms),
    }


def _one_shot(payload, timeout, retries, record, opener=None):
    attempt, status, raw = post_info(payload, timeout, retries, opener=opener)
    record(payload, attempt, status, raw)
    ok = status == 200 and bool(raw)
    return {"complete": ok, "http_status": status, "raw": raw}


def _mark_historical_orders(row, row_cap=HISTORICAL_ORDERS_MAX):
    if not row.get("complete"):
        return row
    try:
        parsed = _parse_json(row.get("raw"))
    except CaptureError:
        row["complete"] = False
        row["reason"] = "response was not json"
        return row
    if not isinstance(parsed, list):
        row["complete"] = False
        row["reason"] = "historicalOrders response is not a list"
    elif len(parsed) >= int(row_cap):
        row["complete"] = False
        row["reason"] = f"historicalOrders returns at most {int(row_cap)} orders"
    return row


def _expected_opens(since_ms, end_ms, step):
    if end_ms <= since_ms or step <= 0:
        return []
    return list(range(int(since_ms), int(end_ms), int(step)))


def _candle_coverage(raw, since_ms, end_ms, step):
    expected = _expected_opens(since_ms, end_ms, step)
    if not expected:
        return False
    try:
        parsed = _parse_json(raw)
    except CaptureError:
        return False
    if not isinstance(parsed, list):
        return False
    opens = set()
    for candle in parsed:
        if isinstance(candle, dict) and candle.get("t") is not None:
            opens.add(int(candle["t"]))
    return all(open_ms in opens for open_ms in expected)


def _public_row(row):
    return {key: value for key, value in row.items() if key != "raw"}


def _candle_limit_reason(since_ms, interval, clock_ms):
    step = INTERVAL_MS[interval]
    oldest = int(clock_ms) - CANDLE_HISTORY_BARS * step
    if int(since_ms) < oldest:
        return (
            f"candleSnapshot keeps only the most recent {CANDLE_HISTORY_BARS} "
            f"{interval} candles"
        )
    return None


def _check_capture_inputs(since_ms, interval, timeout, retries, basis_probe_bars=0,
                          basis_poll_seconds=DEFAULT_BASIS_POLL_S):
    if interval not in INTERVAL_MS:
        raise CaptureError(f"interval must be one of {sorted(INTERVAL_MS)}, got {interval!r}")
    if int(since_ms) % INTERVAL_MS[interval] != 0:
        raise CaptureError(f"--since-ms {int(since_ms)} is not on a {interval} boundary")
    if timeout <= 0:
        raise CaptureError("timeout must be positive")
    if retries < 1:
        raise CaptureError("retries must be at least 1")
    if (isinstance(basis_probe_bars, bool) or not isinstance(basis_probe_bars, int)
            or basis_probe_bars < 0 or basis_probe_bars > BASIS_PROBE_MAX_BARS):
        raise CaptureError(
            f"--basis-probe-bars must be an integer from 0 to {BASIS_PROBE_MAX_BARS}")
    poll = float(basis_poll_seconds)
    if not (BASIS_POLL_MIN_S <= poll <= BASIS_POLL_MAX_S):
        raise CaptureError(
            f"--basis-poll-seconds must be from {BASIS_POLL_MIN_S:g} to {BASIS_POLL_MAX_S:g}")


def _probe_rows(raw):
    try:
        parsed = _parse_json(raw)
    except CaptureError:
        return None, "response was not json"
    if not isinstance(parsed, list):
        return None, "recentTrades response is not a list"
    for row in parsed:
        if not isinstance(row, dict) or any(row.get(key) is None for key in ("tid", "time", "px")):
            return None, "trade row without tid, time or px"
    return parsed, None


def _probe_ranges(polls):
    ranges = []
    previous = None
    for rows in polls:
        if not rows:
            previous = None
            continue
        tids = {str(row["tid"]) for row in rows}
        times = [int(row["time"]) for row in rows]
        if previous is not None and tids & previous and ranges:
            ranges[-1][1] = max(ranges[-1][1], max(times))
        else:
            ranges.append([min(times), max(times)])
        previous = tids
    return ranges


def _basis_probe(coins, interval, bars, poll_seconds, timeout, retries, record, opener=None,
                 now_fn=None, sleep_fn=None):
    if bars <= 0 or not coins:
        return {}
    clock = now_fn if now_fn is not None else (lambda: int(time.time() * 1000))
    pause = sleep_fn if sleep_fn is not None else time.sleep
    step = INTERVAL_MS[interval]
    state = {coin: {"polls": [], "complete": True, "reason": None, "requests": 0} for coin in coins}
    first_ms = None
    target_end = None
    settle_until = None
    while True:
        for coin in coins:
            slot = state[coin]
            if not slot["complete"]:
                continue
            try:
                attempt, status, raw = post_info(
                    {"type": "recentTrades", "coin": coin}, timeout, retries, opener=opener)
            except CaptureError as exc:
                slot["complete"] = False
                slot["reason"] = f"request failed: {exc}"
                continue
            record({"type": "recentTrades", "coin": coin}, attempt, status, raw, purpose="basis_probe")
            slot["requests"] += 1
            if status != 200:
                slot["complete"] = False
                slot["reason"] = f"status {status}"
                continue
            rows, reason = _probe_rows(raw)
            if reason:
                slot["complete"] = False
                slot["reason"] = reason
                continue
            slot["polls"].append(rows)
        now = int(clock())
        if first_ms is None:
            first_ms = now
            first_open = (first_ms // step + 1) * step
            target_end = first_open + bars * step
            settle_until = target_end + min(step, BASIS_SETTLE_MAX_MS)
        live = [coin for coin in coins if state[coin]["complete"]]
        if not live:
            break
        if now >= target_end:
            settled = all(
                (_probe_ranges(state[coin]["polls"]) or [[0, 0]])[-1][1] >= target_end
                for coin in live)
            if settled or now >= settle_until:
                break
        pause(float(poll_seconds))
    first_open = target_end - bars * step
    out = {}
    for coin in coins:
        slot = state[coin]
        snapshot_ref = None
        if slot["complete"]:
            payload = {
                "type": "candleSnapshot",
                "req": {
                    "coin": coin,
                    "interval": interval,
                    "startTime": int(first_open),
                    "endTime": int(target_end),
                },
            }
            try:
                attempt, status, raw = post_info(payload, timeout, retries, opener=opener)
            except CaptureError as exc:
                slot["complete"] = False
                slot["reason"] = f"request failed: {exc}"
            else:
                snapshot_ref = record(payload, attempt, status, raw, purpose="basis_probe")
                if status != 200 or not _candle_coverage(raw, first_open, target_end, step):
                    slot["complete"] = False
                    slot["reason"] = "probe snapshot_incomplete"
        entry = {
            "complete": slot["complete"],
            "interval": interval,
            "polls": slot["requests"],
            "probe_from_ms": int(first_open),
            "probe_to_ms": int(target_end),
            "ranges": _probe_ranges(slot["polls"]),
            "snapshot_ref": snapshot_ref,
        }
        if slot["reason"]:
            entry["reason"] = slot["reason"]
        out[coin] = entry
    return out


def capture(exports, address, since_ms, end_ms, out_dir, timeout, retries, interval, opener=None, clock_ms=None,
            basis_probe_bars=0, basis_poll_seconds=DEFAULT_BASIS_POLL_S, now_fn=None, sleep_fn=None):
    _check_capture_inputs(since_ms, interval, timeout, retries, basis_probe_bars, basis_poll_seconds)
    step = INTERVAL_MS[interval]
    now_ms = int(time.time() * 1000) if clock_ms is None else int(clock_ms)
    oids = []
    coins = []
    seen_oid = set()
    seen_coin = set()
    export_hashes = []
    for path in exports:
        digest = sha256_file(path)
        export_hashes.append({"path": os.path.basename(path), "sha256": digest})
        found_oids, found_coins = read_export_targets(path)
        for oid in found_oids:
            if oid not in seen_oid:
                seen_oid.add(oid)
                oids.append(oid)
        for coin in found_coins:
            if coin not in seen_coin:
                seen_coin.add(coin)
                coins.append(coin)
    oids.sort()
    coins = sorted(coins)
    responses_dir = os.path.join(out_dir, "responses")
    requests_path = os.path.join(out_dir, "requests.jsonl")
    n = 0
    failed = False

    def record(payload, attempt, status, raw, purpose=None):
        nonlocal n, failed
        n += 1
        digest = sha256_bytes(raw or b"")
        name = f"{n}.json"
        with open(os.path.join(responses_dir, name), "wb") as fh:
            fh.write(raw or b"")
        line = {
            "n": n,
            "type": payload.get("type"),
            "body": _redact(payload),
            "timeout_s": timeout,
            "attempt": attempt,
            "http_status": status,
            "response_sha256": digest,
            "response_file": f"responses/{name}",
        }
        if payload.get("type") == "userFillsByTime":
            line["startTime"] = payload.get("startTime")
        if purpose:
            line["purpose"] = purpose
        if "coin" in payload:
            line["coin"] = payload["coin"]
        req = payload.get("req")
        if isinstance(req, dict) and req.get("coin"):
            line["coin"] = req["coin"]
        with open(requests_path, "a") as fh:
            fh.write(canonical(line) + "\n")
        if status != 200:
            failed = True
        return f"responses/{name}"

    fills = _page_user_fills(
        address, since_ms, end_ms, timeout, retries, record, opener=opener)
    if not fills["complete"]:
        failed = True
    historical = _one_shot(
        {"type": "historicalOrders", "user": address}, timeout, retries, record, opener=opener)
    _mark_historical_orders(historical)
    if not historical["complete"]:
        failed = True
    order_rows = []
    for oid in oids:
        row = _one_shot(
            {"type": "orderStatus", "user": address, "oid": oid},
            timeout, retries, record, opener=opener)
        row["oid"] = oid
        order_rows.append(row)
        if not row["complete"]:
            failed = True
    trade_rows = []
    candle_rows = []
    for coin in coins:
        trades = _one_shot(
            {"type": "recentTrades", "coin": coin}, timeout, retries, record, opener=opener)
        trades["coin"] = coin
        trade_rows.append(trades)
        candles = _one_shot({
            "type": "candleSnapshot",
            "req": {
                "coin": coin,
                "interval": interval,
                "startTime": int(since_ms),
                "endTime": int(end_ms),
            },
        }, timeout, retries, record, opener=opener)
        candles["coin"] = coin
        candles["interval"] = interval
        limit_reason = _candle_limit_reason(since_ms, interval, now_ms)
        if limit_reason:
            candles["complete"] = False
            candles["reason"] = limit_reason
        elif candles["complete"] and not _candle_coverage(candles.get("raw"), since_ms, end_ms, step):
            candles["complete"] = False
            candles["reason"] = "snapshot_incomplete"
        candle_rows.append(candles)
        if not trades["complete"] or not candles["complete"]:
            failed = True
    probe = _basis_probe(
        coins, interval, int(basis_probe_bars), basis_poll_seconds, timeout, retries, record,
        opener=opener, now_fn=now_fn, sleep_fn=sleep_fn)
    if any(not row["complete"] for row in probe.values()):
        failed = True
    bundle = {
        "basis_probe": probe,
        "schema": SCHEMA,
        "schema_version": SCHEMA_VERSION,
        "inputs": {
            "address_sha256": sha256_bytes(address.encode("utf-8")),
            "basis_poll_seconds": float(basis_poll_seconds),
            "basis_probe_bars": int(basis_probe_bars),
            "end_ms": int(end_ms),
            "export_sha256": export_hashes,
            "interval": interval,
            "since_ms": int(since_ms),
        },
        "completeness": {
            "candleSnapshot": [_public_row(row) for row in candle_rows],
            "historicalOrders": _public_row(historical),
            "orderStatus": [_public_row(row) for row in order_rows],
            "recentTrades": [_public_row(row) for row in trade_rows],
            "userFillsByTime": fills,
        },
        "page_cap": PAGE_CAP,
        "captured_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }
    with open(os.path.join(out_dir, "bundle.json"), "w") as fh:
        json.dump(bundle, fh, sort_keys=True, indent=2)
        fh.write("\n")
    if failed:
        raise CaptureError("one or more info requests failed or a capture stream is incomplete")


def _address_from(args):
    raw = (args.address or os.environ.get("HYPERLIQUID_ACCOUNT_ADDRESS") or "").strip()
    if not raw:
        raise CaptureError("pass --address or set HYPERLIQUID_ACCOUNT_ADDRESS")
    if len(raw) != 42 or not raw.startswith("0x"):
        raise CaptureError("address must be a 0x-prefixed 40-digit hex string")
    hexpart = raw[2:]
    if any(c not in "0123456789abcdefABCDEF" for c in hexpart):
        raise CaptureError("address must be a 0x-prefixed 40-digit hex string")
    return raw


def main(argv):
    parser = argparse.ArgumentParser(
        description="Read-only Hyperliquid info capture for resting take-profit orders.")
    parser.add_argument("--export", action="append", required=True,
                        help="go-trader booked-ledger export; repeatable")
    parser.add_argument("--address", default="",
                        help="account address; else HYPERLIQUID_ACCOUNT_ADDRESS")
    parser.add_argument("--since-ms", type=int, required=True)
    parser.add_argument("--end-ms", type=int, required=True)
    parser.add_argument("--interval", required=True, choices=sorted(INTERVAL_MS))
    parser.add_argument("--out", required=True,
                        help="new empty directory outside the repository")
    parser.add_argument("--timeout", type=float, default=DEFAULT_TIMEOUT_S)
    parser.add_argument("--retries", type=int, default=DEFAULT_RETRIES)
    parser.add_argument("--basis-probe-bars", type=int, default=0,
                        help=f"after the capture, poll public recentTrades until this many full "
                             f"--interval bars close (0 = off, maximum {BASIS_PROBE_MAX_BARS})")
    parser.add_argument("--basis-poll-seconds", type=float, default=DEFAULT_BASIS_POLL_S,
                        help=f"seconds between basis probe polls ({BASIS_POLL_MIN_S:g} to {BASIS_POLL_MAX_S:g})")
    args = parser.parse_args(argv)
    if args.since_ms < 0 or args.end_ms <= args.since_ms:
        raise CaptureError("--since-ms must be >= 0 and less than --end-ms")
    address = _address_from(args)
    _check_capture_inputs(
        args.since_ms, args.interval, args.timeout, args.retries,
        args.basis_probe_bars, args.basis_poll_seconds)
    for path in args.export:
        read_export_targets(path)
    repo_root = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
    out = _prepare_out(args.out, repo_root)
    capture(
        args.export, address, args.since_ms, args.end_ms, out, args.timeout, args.retries, args.interval,
        basis_probe_bars=args.basis_probe_bars, basis_poll_seconds=args.basis_poll_seconds)


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except CaptureError as exc:
        print(str(exc), file=sys.stderr)
        sys.exit(1)

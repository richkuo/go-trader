#!/usr/bin/env python3

import contextlib
import importlib.util
import io
import json
import os
import sys
import time
import traceback
from urllib.parse import parse_qs, urlsplit

_HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(_HERE, "..", "shared_tools"))

SCRIPTS = ("check_strategy", "check_regime", "check_options", "fetch_option_marks")
MARKETS_PATH = "/api/v3/exchangeInfo"
KLINES_PATH = "/api/v3/klines"
TICKER_PATH = "/api/v3/ticker/24hr"


def _load(name):
    spec = importlib.util.spec_from_file_location(name, os.path.join(_HERE, f"{name}.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _raise_status(exchange, failure, url, method):
    import ccxt
    import requests

    status, body = int(failure["status"]), failure["body"]
    if status == 0:
        raise ccxt.NetworkError(" ".join([exchange.id, method, url]))
    response = requests.Response()
    response.status_code, response.url = status, url
    try:
        response.raise_for_status()
        raise requests.HTTPError(f"unexpected status {status}", response=response)
    except requests.HTTPError as e:
        exchange.handle_errors(status, "", url, method, {}, body, exchange.parse_json(body), {}, None)
        exchange.handle_http_status_code(status, "", url, method, body)
        raise ccxt.ExchangeError(" ".join([exchange.id, method, url])) from e


def _recorded_fetch(replies):
    markets = replies["markets"]
    candles = {(c["symbol"], c["interval"], c.get("start", "")): c for c in replies["candles"]}
    tickers = {t["symbol"]: t["body"] for t in replies.get("tickers") or []}
    failures = {(f["path"], f["symbol"], f["interval"], f["start"]): f for f in replies.get("failures") or []}

    def fetch(self, url, method="GET", headers=None, body=None):
        parts = urlsplit(url)
        query = {k: v[-1] for k, v in parse_qs(parts.query).items()}
        symbol, interval, start = (query.get(k, "") for k in ("symbol", "interval", "startTime"))
        failure = failures.get((parts.path, symbol, interval, start))
        if method == "GET" and failure is not None:
            _raise_status(self, failure, url, method)
        if method == "GET" and parts.path == MARKETS_PATH and markets:
            return self.parse_json(markets)
        if method == "GET" and parts.path == TICKER_PATH and symbol in tickers:
            return self.parse_json(tickers[symbol])
        reply = candles.get((symbol, interval, start))
        if method != "GET" or parts.path != KLINES_PATH or reply is None or "endTime" in query:
            raise RuntimeError(f"no recorded reply for {method} {parts.path} {query}")
        limit = int(query["limit"])
        if limit > int(reply["limit"]):
            raise RuntimeError(f"the recorded reply for {query} holds at most {reply['limit']} rows")
        return self.parse_json(reply["body"])[-limit:]

    return fetch


def _run(module, args, stdin):
    stdout, stderr, code = io.StringIO(), io.StringIO(), 0
    saved = sys.argv, sys.stdin
    sys.argv, sys.stdin = [module.__file__, *args], io.StringIO(stdin)
    try:
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            try:
                module.main()
            except SystemExit as e:
                code = e.code if isinstance(e.code, int) else int(e.code is not None)
            except Exception:
                traceback.print_exc()
                code = 1
    finally:
        sys.argv, sys.stdin = saved
    return {"stdout": stdout.getvalue(), "stderr": stderr.getvalue()[-4000:], "code": code}


def main():
    request = json.load(sys.stdin)
    import ccxt

    if request.get("replies") is not None:
        ccxt.Exchange.fetch = _recorded_fetch(request["replies"])
    ccxt.Exchange.throttle = lambda self, cost=None: None
    now = (int(request["cutoff_ms"]) + 0.5) / 1000
    time.time = lambda: now
    modules = {name: _load(name) for name in SCRIPTS}
    stdin = request.get("stdin") or {}
    results = [{"id": case["id"], **_run(modules[case["script"]], case["args"], stdin.get(case["id"], ""))} for case in request["cases"]]
    json.dump({"results": results}, sys.stdout)


if __name__ == "__main__":
    main()

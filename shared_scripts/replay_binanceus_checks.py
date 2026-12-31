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

SCRIPTS = ("check_strategy", "check_regime")
MARKETS_PATH = "/api/v3/exchangeInfo"
KLINES_PATH = "/api/v3/klines"


def _load(name):
    spec = importlib.util.spec_from_file_location(name, os.path.join(_HERE, f"{name}.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _recorded_fetch(replies):
    markets = replies["markets"]
    candles = {(c["symbol"], c["interval"]): c for c in replies["candles"]}

    def fetch(self, url, method="GET", headers=None, body=None):
        parts = urlsplit(url)
        query = {k: v[-1] for k, v in parse_qs(parts.query).items()}
        if method == "GET" and parts.path == MARKETS_PATH:
            return self.parse_json(markets)
        reply = candles.get((query.get("symbol"), query.get("interval")))
        if method != "GET" or parts.path != KLINES_PATH or reply is None or "startTime" in query or "endTime" in query:
            raise RuntimeError(f"no recorded reply for {method} {parts.path} {query}")
        limit = int(query["limit"])
        if limit > int(reply["limit"]):
            raise RuntimeError(f"the recorded reply for {query} holds at most {reply['limit']} rows")
        return self.parse_json(reply["body"])[-limit:]

    return fetch


def _run(module, args):
    stdout, stderr, code = io.StringIO(), io.StringIO(), 0
    saved = sys.argv
    sys.argv = [module.__file__, *args]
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
        sys.argv = saved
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
    results = [{"id": case["id"], **_run(modules[case["script"]], case["args"])} for case in request["cases"]]
    json.dump({"results": results}, sys.stdout)


if __name__ == "__main__":
    main()

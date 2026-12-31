import contextlib
import datetime
import importlib.util
import io
import json
import os
import socket
import sys
import time
import traceback
import warnings
from types import SimpleNamespace
from urllib.parse import urlsplit

SCRIPTS_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..")
SCRIPTS = ("check_robinhood", "check_regime", "check_options", "fetch_option_marks")
YAHOO_HOSTS = ("query1.finance.yahoo.com", "query2.finance.yahoo.com", "fc.yahoo.com", "guce.yahoo.com")
ROBINHOOD_HOSTS = ("api.robinhood.com",)


def load(name):
    spec = importlib.util.spec_from_file_location(name, os.path.join(SCRIPTS_DIR, f"{name}.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def block_other_hosts(*servers):
    allowed = {(parts.hostname, parts.port) for parts in map(urlsplit, servers) if parts.hostname}
    real_connect = socket.socket.connect

    def connect(self, address, *args, **kwargs):
        if self.family in (socket.AF_INET, socket.AF_INET6) and address[:2] not in allowed:
            raise OSError(f"the reference program refuses a connection to {address!r}")
        return real_connect(self, address, *args, **kwargs)

    socket.socket.connect = connect


def redirect_yahoo(current):
    import requests

    send = requests.Session.request

    def request(self, method, url, *args, **kwargs):
        parts = urlsplit(url)
        if current["robinhood"] and parts.hostname in ROBINHOOD_HOSTS:
            query = f"?{parts.query}" if parts.query else ""
            return send(self, method, f"{current['robinhood']}/{current['id']}/{parts.hostname}{parts.path}{query}", *args, **kwargs)
        if parts.hostname not in YAHOO_HOSTS:
            raise RuntimeError(f"the reference program refuses {method} {url}")
        return send(self, method, f"{current['server']}/{current['id']}{parts.path}", *args, **kwargs)

    requests.Session.request = request


def pin_adapter_clock(module, current):
    class Pinned(datetime.datetime):
        @classmethod
        def now(cls, tz=None):
            return cls.fromtimestamp(current["now"], tz)

    load_adapter = module._load_adapter

    def pinned(*args, **kwargs):
        adapter = load_adapter(*args, **kwargs)
        type(adapter).get_real_expiry.__globals__["datetime"] = Pinned
        return adapter

    module._load_adapter = pinned


def print_candles():
    from adapter import ASSET_CLASS_CRYPTO, RobinhoodExchangeAdapter

    symbol, timeframe, limit = sys.argv[1:]
    adapter = RobinhoodExchangeAdapter(mode="paper", asset_class=ASSET_CLASS_CRYPTO)
    print(json.dumps({"rows": adapter.get_ohlcv(symbol, interval=timeframe, limit=int(limit))}))


def run(module, args, stdin):
    stdout, stderr, code = io.StringIO(), io.StringIO(), 0
    saved, saved_stdin = sys.argv, sys.stdin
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
        sys.argv, sys.stdin = saved, saved_stdin
    return {"stdout": stdout.getvalue(), "stderr": stderr.getvalue()[-4000:], "code": code}


def main():
    request = json.load(sys.stdin)
    current = {"server": request["server"], "robinhood": request.get("robinhood", ""), "id": "", "now": time.time()}
    block_other_hosts(current["server"], current["robinhood"])
    redirect_yahoo(current)
    time.time = lambda: current["now"]
    modules = {name: load(name) for name in SCRIPTS}
    for name in ("check_options", "fetch_option_marks"):
        pin_adapter_clock(modules[name], current)
    modules["candles"] = SimpleNamespace(__file__="candles", main=print_candles)
    from yfinance.data import YfData

    warnings.simplefilter("ignore")
    results = []
    for case in request["cases"]:
        current.update(id=case["path"], now=(case["now_ms"] + 0.5) / 1000)
        YfData.cache_get.cache_clear()
        results.append({"id": case["id"], **run(modules[case["script"]], case["args"], case.get("stdin", ""))})
    json.dump({"results": results}, sys.stdout)


if __name__ == "__main__":
    main()

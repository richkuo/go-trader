import importlib
import importlib.abc
import importlib.machinery
import json
import os
import socket
import sys
import time
from urllib.parse import parse_qs

_MODE = os.environ.get("RH_OFFLINE_STUB_MODE", "")
_MODES = (
    "login_ok",
    "login_rejected",
    "transport_error",
    "order_accepted",
    "order_rejected",
    "order_unknown",
    "login_no_refresh_token",
    "login_empty_token",
    "transport_error_secret",
    "login_verification_required",
    "routes",
    "forward",
)
_TOKEN_OK_MODES = ("login_ok",)
_OFFLINE_TOKEN = "offline-access-token"
_ORDER_MODES = ("order_accepted", "order_rejected", "order_unknown")
_PAIR_ID = "offline-btc-pair"
_NOISE_MARKER = "robinhood offline stub stdout noise"


class _LazyPatchFinder(importlib.abc.MetaPathFinder):
    def __init__(self, patches):
        self._patches = patches

    def find_spec(self, name, path, target=None):
        patch = self._patches.get(name)
        if patch is None:
            return None
        spec = importlib.machinery.PathFinder.find_spec(name, path)
        if spec is None or spec.loader is None:
            return None
        original = spec.loader.exec_module

        def exec_module(module):
            original(module)
            patch(module)

        spec.loader.exec_module = exec_module
        return spec


def _patch_on_import(patches):
    for name in patches:
        if name in sys.modules:
            raise RuntimeError("offline stub: %s was imported before its patch" % name)
    sys.meta_path.insert(0, _LazyPatchFinder(patches))


def _install():
    if _MODE not in _MODES:
        sys.stderr.write("robinhood offline stub: unknown RH_OFFLINE_STUB_MODE %r\n" % _MODE)
        sys.stderr.flush()
        os._exit(97)

    real_connect = socket.socket.connect

    def blocked_connect(self, address, *args, **kwargs):
        if self.family in (socket.AF_INET, socket.AF_INET6):
            raise OSError("network blocked by the robinhood offline stub: %r" % (address,))
        return real_connect(self, address, *args, **kwargs)

    socket.socket.connect = blocked_connect

    def patch_curl(curl_requests):
        def blocked_curl(self, method, url, *args, **kwargs):
            raise OSError("network blocked by the robinhood offline stub: %s %s" % (method, url))

        curl_requests.Session.request = blocked_curl

    yahoo_log = os.environ.get("RH_OFFLINE_STUB_YAHOO_LOG", "")

    def stub_history(self, *args, **kwargs):
        import pandas as pd

        if yahoo_log:
            with open(yahoo_log, "a") as f:
                f.write(json.dumps({"yahoo": getattr(self, "ticker", ""), "period": kwargs.get("period"),
                                    "interval": kwargs.get("interval")}) + "\n")
        if kwargs.get("interval") == "1d" and os.environ.get("RH_OFFLINE_STUB_DAILY") == "error":
            raise RuntimeError("robinhood offline stub: daily history failure")
        n = 260
        index = pd.date_range(end=pd.Timestamp("2026-10-01 00:00", tz="UTC"), periods=n, freq="h")
        close = [100.0 + ((i * 7) % 23) - 11 + i * 0.05 for i in range(n)]
        return pd.DataFrame(
            {
                "Open": close,
                "High": [c + 1.0 for c in close],
                "Low": [c - 1.0 for c in close],
                "Close": close,
                "Volume": [1000.0] * n,
            },
            index=index,
        )

    def patch_yfinance(yfinance):
        yfinance.Ticker.history = stub_history

    import requests
    import requests.adapters
    import requests.models

    def response(request, status, body):
        resp = requests.models.Response()
        resp.status_code = status
        resp._content = json.dumps(body).encode()
        resp.headers["Content-Type"] = "application/json"
        resp.url = request.url
        resp.request = request
        resp.reason = "robinhood offline stub"
        resp.encoding = "utf-8"
        return resp

    def order_answer(request):
        path = request.url.split("?", 1)[0]
        if request.method == "GET" and path == "https://nummus.robinhood.com/currency_pairs/":
            return response(request, 200, {"next": None, "results": [
                {"id": _PAIR_ID, "symbol": "BTC-USD", "asset_currency": {"code": "BTC"},
                 "min_order_size": "0.000001", "min_order_quantity_increment": "0.00000001", "max_order_size": "20",
                 "min_order_price_increment": "0.01"},
            ]})
        if request.method == "GET" and path == "https://api.robinhood.com/marketdata/forex/quotes/%s/" % _PAIR_ID:
            return response(request, 200, {"id": _PAIR_ID, "ask_price": "100.00", "bid_price": "99.00", "mark_price": "99.50"})
        if request.method == "GET" and path == "https://nummus.robinhood.com/accounts/":
            return response(request, 200, {"next": None, "results": [{"id": "offline-account"}]})
        if request.method == "GET" and path == "https://nummus.robinhood.com/holdings/":
            return response(request, 200, {"next": None, "results": [
                {"quantity": "0.5", "quantity_available": "0.5", "currency": {"code": "BTC"}, "cost_bases": [{"direct_cost_basis": "50.00"}]},
            ]})
        if request.method == "POST" and path == "https://nummus.robinhood.com/orders/":
            if _MODE == "order_rejected":
                return response(request, 400, {"detail": "robinhood offline stub: insufficient buying power"})
            if _MODE == "order_unknown":
                return response(request, 503, {"detail": "robinhood offline stub has no answer for this request"})
            body = json.loads(request.body or b"{}")
            return response(request, 201, {
                "id": "offline-order-1",
                "state": "unconfirmed",
                "side": body.get("side"),
                "quantity": str(body.get("quantity")),
                "price": str(body.get("price")),
                "average_price": None,
                "cumulative_quantity": "0",
            })
        return None

    routes = {}
    route_counts = {}
    if _MODE == "routes":
        with open(os.environ["RH_OFFLINE_STUB_ROUTES"]) as f:
            routes = json.load(f)
    route_log = os.environ.get("RH_OFFLINE_STUB_LOG", "")

    def token_device(request):
        body = request.body
        if isinstance(body, bytes):
            body = body.decode("utf-8", "replace")
        if not isinstance(body, str):
            return None
        values = parse_qs(body).get("device_token")
        return values[0] if values else None

    def log_route_request(request, timeout, listed):
        if not route_log:
            return
        token_post = "/oauth2/token/" in request.url
        body = None if token_post else request.body
        if isinstance(body, bytes):
            body = body.decode("utf-8", "replace")
        try:
            parsed = json.loads(body) if body else None
        except ValueError:
            parsed = body
        record = {
            "method": request.method,
            "url": request.url,
            "timeout": list(timeout) if isinstance(timeout, tuple) else timeout,
            "body": parsed,
            "listed": listed,
            "pid": os.getpid(),
            "auth": bool(request.headers.get("Authorization")),
            "authorization": request.headers.get("Authorization") if not token_post else None,
        }
        if token_post:
            record["device_token"] = token_device(request)
        with open(route_log, "a") as f:
            f.write(json.dumps(record) + "\n")

    def route_answer(request, timeout):
        key = request.method + " " + request.url
        items = routes.get(key)
        if items is None:
            for pattern in sorted(routes):
                if pattern.endswith("*") and key.startswith(pattern[:-1]):
                    key, items = pattern, routes[pattern]
                    break
        if items is None and request.method == "POST" and "/oauth2/token/" in request.url:
            log_route_request(request, timeout, True)
            return response(request, 200, {
                "access_token": _OFFLINE_TOKEN,
                "token_type": "Bearer",
                "refresh_token": "offline-refresh-token",
                "expires_in": 86400,
                "scope": "internal",
            })
        log_route_request(request, timeout, items is not None)
        if items is None:
            raise RuntimeError("robinhood offline stub: unlisted request " + key)
        n = route_counts.get(key, 0)
        route_counts[key] = n + 1
        item = items[min(n, len(items) - 1)]
        if item.get("sleep_s"):
            time.sleep(float(item["sleep_s"]))
        failure = item.get("raise")
        if failure == "connect_timeout":
            raise requests.exceptions.ConnectTimeout("robinhood offline stub: connect timeout for %s" % request.url)
        if failure == "new_connection":
            from urllib3.exceptions import NewConnectionError
            raise requests.exceptions.ConnectionError(NewConnectionError(None, "robinhood offline stub: connection refused"))
        if failure == "read_timeout":
            raise requests.exceptions.ReadTimeout("robinhood offline stub: read timeout for %s" % request.url)
        if failure == "connection":
            raise requests.exceptions.ConnectionError("robinhood offline stub: connection reset for %s" % request.url)
        resp = requests.models.Response()
        resp.status_code = item.get("status", 200)
        if "json" in item:
            resp._content = json.dumps(item["json"]).encode()
        else:
            resp._content = item.get("text", "").encode()
        resp.headers["Content-Type"] = "application/json"
        for name, value in (item.get("headers") or {}).items():
            resp.headers[name] = value
        resp.url = request.url
        resp.request = request
        resp.reason = "robinhood offline stub"
        resp.encoding = "utf-8"
        return resp

    def forward_answer(request):
        import http.client
        from urllib.parse import urlsplit

        venue = urlsplit(os.environ["RH_OFFLINE_STUB_FORWARD"])
        target = urlsplit(request.url)
        connection = http.client.HTTPConnection(venue.hostname, venue.port, timeout=30)
        connection.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        real_connect(connection.sock, (venue.hostname, venue.port))
        path = "/" + target.netloc + target.path + ("?" + target.query if target.query else "")
        connection.request(request.method, path, body=request.body, headers=dict(request.headers, **{"X-Offline-Stub": "1"}))
        reply = connection.getresponse()
        body = reply.read()
        connection.close()
        failure = reply.headers.get("X-Offline-Raise", "")
        if failure in ("new_connection", "close_unread"):
            from urllib3.exceptions import NewConnectionError
            raise requests.exceptions.ConnectionError(NewConnectionError(None, "robinhood offline stub: connection refused"))
        if failure == "read_timeout":
            raise requests.exceptions.ReadTimeout("robinhood offline stub: read timeout for %s" % request.url)
        if failure:
            raise requests.exceptions.ConnectionError("robinhood offline stub: connection reset for %s" % request.url)
        resp = requests.models.Response()
        resp.status_code = reply.status
        resp._content = body
        for name, value in reply.headers.items():
            resp.headers[name] = value
        resp.url = request.url
        resp.request = request
        resp.reason = reply.reason
        resp.encoding = "utf-8"
        return resp

    def log_request(request):
        if not route_log:
            return
        authorization = request.headers.get("Authorization")
        record = {
            "method": request.method,
            "url": request.url.split("?", 1)[0],
            "auth": bool(authorization),
            "auth_is_offline_token": authorization == "Bearer " + _OFFLINE_TOKEN,
        }
        if "/oauth2/token/" in request.url:
            record["device_token"] = token_device(request)
        with open(route_log, "a") as f:
            f.write(json.dumps(record) + "\n")

    def token_answer(request):
        if _MODE in _TOKEN_OK_MODES or _MODE in _ORDER_MODES:
            return response(request, 200, {
                "access_token": _OFFLINE_TOKEN,
                "token_type": "Bearer",
                "refresh_token": "offline-refresh-token",
                "expires_in": 86400,
                "scope": "internal",
            })
        if _MODE == "login_no_refresh_token":
            return response(request, 200, {
                "access_token": _OFFLINE_TOKEN,
                "token_type": "Bearer",
                "expires_in": 86400,
                "scope": "internal",
            })
        if _MODE == "login_empty_token":
            return response(request, 200, {
                "access_token": "",
                "token_type": "Bearer",
                "refresh_token": "offline-refresh-token",
                "expires_in": 86400,
                "scope": "internal",
            })
        if _MODE == "login_verification_required":
            return response(request, 200, {"verification_workflow": {"id": "offline-workflow"}})
        return response(request, 400, {"detail": "robinhood offline stub rejected the credentials"})

    def stub_send(self, request, *args, **kwargs):
        if _MODE == "routes":
            return route_answer(request, kwargs.get("timeout"))
        if _MODE == "forward":
            return forward_answer(request)
        log_request(request)
        if _MODE == "transport_error":
            raise requests.exceptions.ConnectionError("robinhood offline stub: transport down for %s" % request.url)
        if _MODE == "transport_error_secret":
            raise requests.exceptions.ConnectionError("robinhood offline stub: transport down for %s %s %s" % (
                os.environ.get("ROBINHOOD_USERNAME", ""),
                os.environ.get("ROBINHOOD_PASSWORD", ""),
                os.environ.get("ROBINHOOD_TOTP_SECRET", ""),
            ))
        if _MODE in _ORDER_MODES:
            answer = order_answer(request)
            if answer is not None:
                return answer
        if request.method == "POST" and "/oauth2/token/" in request.url:
            return token_answer(request)
        return response(request, 503, {"detail": "robinhood offline stub has no answer for this request"})

    requests.adapters.HTTPAdapter.send = stub_send

    def patch_pyotp(pyotp):
        real_now = pyotp.TOTP.now

        def noisy_now(self, *args, **kwargs):
            sys.stdout.write(_NOISE_MARKER + "\n")
            sys.stdout.flush()
            return real_now(self, *args, **kwargs)

        pyotp.TOTP.now = noisy_now

    def patch_authentication(authentication):
        import types

        authentication.time = types.SimpleNamespace(sleep=lambda seconds: None, time=time.time)

    patches = {"curl_cffi.requests": patch_curl, "yfinance": patch_yfinance}
    if os.environ.get("RH_OFFLINE_STUB_STDOUT_NOISE") == "1":
        patches["pyotp"] = patch_pyotp
    if os.environ.get("RH_OFFLINE_STUB_FAST_SLEEP") == "1":
        patches["robin_stocks.robinhood.authentication"] = patch_authentication
    _patch_on_import(patches)
    sys.stderr.write("robinhood offline stub active: %s\n" % _MODE)
    sys.stderr.flush()
    ready = os.environ.get("RH_OFFLINE_STUB_READY", "")
    if ready:
        importlib.import_module("robin_stocks.robinhood")
        with open(ready, "w") as f:
            f.write(repr(time.monotonic()))


if _MODE:
    _install()

import atexit
import io
import json
import os
import socket
import stat
import subprocess
import sys
import threading
import time
from urllib.parse import urlsplit

FD_ENV = "GO_TRADER_HL_CHANNEL_FD"
SHARED_ENV = "GO_TRADER_HL_SHARED_WEIGHT"
RUNTIME_ENV = "GO_TRADER_RUNTIME"
PROTOCOL = 1
MAX_LINE = 4096
HOST_SHARED_DIR = "/var/lib/go-trader/shared/feed-weight"
CONTAINER_SHARED_DIR = "/data/feed-weight"
OFFICIAL_HOSTS = ("https://api.hyperliquid.xyz", "https://api.hyperliquid-testnet.xyz")
ROW_TYPES = ("candleSnapshot", "fundingHistory", "userFills", "userFillsByTime", "recentTrades", "historicalOrders",
             "userFunding", "userNonFundingLedgerUpdates")
MANDATORY_OPERATIONS = ("close", "stop", "cancel", "open_orders", "entry_recovery")
MANDATORY_REPLY_S = 5.0
ORDINARY_REPLY_S = 20.0
PAUSE_S = 60.0
HELPER_EXIT_S = 3.0
MAX_PROTECTIVE_BODY = 64 << 20

_MARK = "_go_trader_hl_metered"
_REPO_ROOT = os.path.dirname(os.path.dirname(os.path.realpath(__file__)))

shared_dir = None
helper_binary = os.path.join(_REPO_ROOT, "go-trader")


class HLRequestNotSent(RuntimeError):
    def __init__(self, cause, detail, paused_until_ms=0):
        super().__init__(f"Hyperliquid request not sent ({cause}): {detail}")
        self.cause = cause
        self.paused_until_ms = paused_until_ms


class _ChannelLost(Exception):
    pass


_lock = threading.RLock()
_local = threading.local()
_state = {
    "given": None,
    "sock": None,
    "buffer": b"",
    "next": 0,
    "hello": None,
    "lost": "",
    "helper": None,
    "operation": "",
    "entered": False,
    "orders": 0,
    "pauses": {},
}


def declare_operation(operation):
    _state["operation"] = str(operation)


def order_mark():
    return _state["orders"]


def not_sent(exc, mark):
    if _state["orders"] != mark:
        return False
    seen = set()
    while exc is not None and id(exc) not in seen:
        if isinstance(exc, HLRequestNotSent):
            return True
        seen.add(id(exc))
        exc = exc.__cause__ or exc.__context__
    return False


def _required():
    value = os.environ.get(SHARED_ENV, "").strip().lower()
    return value not in ("", "auto")


def _shared_directory():
    if shared_dir is not None:
        return shared_dir
    return CONTAINER_SHARED_DIR if os.environ.get(RUNTIME_ENV, "").strip() == "container" else HOST_SHARED_DIR


def _evidence():
    path = _shared_directory()
    try:
        info = os.lstat(path)
    except FileNotFoundError:
        return False
    except OSError:
        return True
    if not stat.S_ISDIR(info.st_mode):
        return True
    try:
        os.lstat(os.path.join(path, "authority.json"))
        return True
    except FileNotFoundError:
        pass
    except OSError:
        return True
    for name in ("policies", "owners", "members"):
        try:
            entries = os.listdir(os.path.join(path, name))
        except FileNotFoundError:
            continue
        except OSError:
            return True
        if any(e.endswith((".json", ".lock")) and ".tmp-" not in e for e in entries):
            return True
    return False


def _host_of(url):
    try:
        parts = urlsplit(str(url))
        host = (parts.hostname or "").lower()
        port = parts.port
    except ValueError:
        return ""
    if not host:
        return ""
    if ":" in host:
        host = f"[{host}]"
    return f"{parts.scheme.lower()}://{host}" + (f":{port}" if port else "")


def _after_fork():
    global _lock
    _lock = threading.RLock()
    for name in ("sock", "given"):
        if _state[name] is not None:
            _state[name].close()
    _state.update({"given": None, "sock": None, "buffer": b"", "hello": None, "lost": "", "helper": None})


os.register_at_fork(after_in_child=_after_fork)


def _adopt_descriptor():
    raw = os.environ.pop(FD_ENV, None)
    if raw is None:
        return
    try:
        fd = int(raw)
        if fd < 3 or not stat.S_ISSOCK(os.fstat(fd).st_mode):
            raise ValueError("it is not a socket")
        os.set_inheritable(fd, False)
        _state["given"] = socket.socket(fileno=fd)
    except (ValueError, OSError) as exc:
        _state["lost"] = f"the request channel descriptor is unusable: {exc}"


def _start_helper():
    ours, theirs = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        helper = subprocess.Popen([helper_binary, "hl-request-helper", f"--protocol={PROTOCOL}"], stdin=theirs,
                                  stdout=subprocess.DEVNULL, close_fds=True, start_new_session=True)
    except OSError as exc:
        ours.close()
        raise _ChannelLost(f"shared request accounting is active and {helper_binary} cannot start: {exc}") from exc
    finally:
        theirs.close()
    _state["helper"] = helper
    return ours


def _lose(why):
    sock = _state["sock"]
    _state["sock"], _state["lost"] = None, why
    if sock is not None:
        try:
            sock.close()
        except OSError:
            pass


def _send_line(message):
    data = (json.dumps(message, separators=(",", ":")) + "\n").encode("utf-8")
    if len(data) > MAX_LINE:
        raise HLRequestNotSent("refused", "the request description is too long")
    _state["sock"].sendall(data)


def _call(message, wait):
    sock = _state["sock"]
    _state["next"] += 1
    message["id"] = _state["next"]
    deadline = time.monotonic() + wait
    try:
        sock.settimeout(wait)
        _send_line(message)
        while True:
            line, sep, rest = _state["buffer"].partition(b"\n")
            if sep:
                _state["buffer"] = rest
                reply = json.loads(line)
                if not isinstance(reply, dict) or reply.get("id") != message["id"]:
                    raise ValueError("the reply does not match the request")
                return reply
            if len(_state["buffer"]) > MAX_LINE:
                raise ValueError("the reply is too long")
            left = deadline - time.monotonic()
            if left <= 0:
                raise TimeoutError("no reply in time")
            sock.settimeout(left)
            chunk = sock.recv(MAX_LINE)
            if not chunk:
                raise ConnectionError("the parent closed the channel")
            _state["buffer"] += chunk
    except (OSError, ValueError) as exc:
        _lose(f"the request channel broke: {exc}")
        raise _ChannelLost(_state["lost"]) from exc


def _connect():
    if _state["lost"]:
        raise _ChannelLost(_state["lost"])
    if _state["hello"] is not None:
        return _state["hello"]
    try:
        sock, _state["given"] = _state["given"], None
        if sock is None:
            if not _required() and not _evidence():
                return None
            sock = _start_helper()
        _state["sock"] = sock
        hello = _call({"m": "hello", "v": PROTOCOL, "operation": _state["operation"][:100],
                       "script": os.path.basename(sys.argv[0] or "")[:100] if sys.argv else ""}, MANDATORY_REPLY_S)
        if hello.get("ok") is not True or hello.get("v") != PROTOCOL or not isinstance(hello.get("hosts"), list):
            _lose("the request channel speaks another protocol; rebuild go-trader for this checkout")
            raise _ChannelLost(_state["lost"])
    except _ChannelLost as exc:
        _state["lost"] = _state["lost"] or str(exc)
        raise
    _state["hello"] = hello
    atexit.register(_goodbye, os.getpid())
    return hello


def _goodbye(pid):
    if pid != os.getpid():
        return
    with _lock:
        if _state["sock"] is not None:
            try:
                _state["sock"].settimeout(1.0)
                _send_line({"m": "bye"})
            except OSError:
                pass
        helper = _state["helper"]
        if helper is not None:
            _lose("this program is stopping")
            try:
                helper.wait(HELPER_EXIT_S)
            except subprocess.TimeoutExpired:
                pass


def _metered(url):
    host = _host_of(url)
    if not host:
        return ""
    with _lock:
        hello = _state["hello"]
        if hello is None and not _state["lost"] and (_state["given"] is not None or host in OFFICIAL_HOSTS):
            try:
                hello = _connect()
            except _ChannelLost:
                hello = None
        hosts = hello["hosts"] if hello else OFFICIAL_HOSTS
    return host if host in hosts else ""


def _describe(host, url, body):
    path = urlsplit(str(url)).path.rstrip("/")
    message = {"m": "admit", "host": host, "kind": "exchange" if path.endswith("/exchange") else "info"}
    try:
        payload = json.loads(body) if body else {}
    except (ValueError, TypeError, UnicodeDecodeError):
        payload = {}
    if not isinstance(payload, dict):
        payload = {}
    if message["kind"] == "exchange":
        action = payload.get("action")
        action = action if isinstance(action, dict) else {}
        message["type"] = str(action.get("type", ""))[:100]
        items = next((action[k] for k in ("orders", "cancels", "modifies") if isinstance(action.get(k), list)), [])
        message["n"] = len(items)
        orders = [i.get("order", i) if isinstance(i, dict) else {} for i in items]
        if orders and message["type"] in ("order", "batchModify"):
            message["reduce_only"] = all(isinstance(o, dict) and o.get("r") is True for o in orders)
            message["trigger"] = all(isinstance(o, dict) and isinstance(o.get("t"), dict) and "trigger" in o["t"] for o in orders)
        return message
    message["type"] = str(payload.get("type", ""))[:100]
    window = payload.get("req") if isinstance(payload.get("req"), dict) else payload
    if isinstance(window.get("interval"), str):
        message["interval"] = window["interval"][:20]
    for key, name in (("startTime", "start"), ("endTime", "end")):
        value = window.get(key)
        if isinstance(value, int) and not isinstance(value, bool) and 0 <= value < 1 << 53:
            message[name] = value
    return message


def _protective_order(message):
    return bool(message.get("reduce_only") and message.get("trigger"))


def _mandatory(message):
    hello = _state["hello"]
    if hello is None:
        operation = _state["operation"]
        mandatory, after_entry = operation in MANDATORY_OPERATIONS, operation == "entry"
    else:
        mandatory, after_entry = hello.get("mandatory") is True, hello.get("after_entry") is True
    if mandatory:
        return True
    if not after_entry:
        return False
    if message["kind"] == "exchange":
        if message["type"] == "order":
            return _protective_order(message)
        return _state["entered"] and message["type"] in ("cancel", "cancelByCloid")
    return _state["entered"]


def _note_pause(host, seconds):
    _state["pauses"][host] = max(_state["pauses"].get(host, 0.0), time.monotonic() + min(max(seconds, 0.0), PAUSE_S))


def _raise_refusal(host, reply):
    until = reply.get("paused_until_ms")
    until = until if isinstance(until, int) and not isinstance(until, bool) else 0
    if until:
        _note_pause(host, until / 1000.0 - time.time())
    raise HLRequestNotSent(str(reply.get("cause", "refused"))[:100], str(reply.get("detail", ""))[:400], until)


def _unshared():
    hello = _state["hello"]
    return hello is not None and hello.get("state") == "none"


def _admit(message):
    host = message["host"]
    with _lock:
        mandatory = _mandatory(message)
        try:
            if _connect() is None:
                return None
            wait = MANDATORY_REPLY_S if mandatory else ORDINARY_REPLY_S
            reply = _call(dict(message), wait)
            while reply.get("ok") is not True and reply.get("retry") is True:
                reply = _call(dict(message), wait)
        except _ChannelLost as exc:
            if not mandatory and not _unshared():
                raise HLRequestNotSent("channel_lost", str(exc)) from exc
            left = _state["pauses"].get(host, 0.0) - time.monotonic()
            if left > 0:
                raise HLRequestNotSent("host_paused", f"{host} is paused for {left:.0f} s after HTTP 429",
                                       int((time.time() + left) * 1000)) from exc
            reply = {"ok": True}
        if reply.get("ok") is not True:
            _raise_refusal(host, reply)
        if message["kind"] == "exchange" and message["type"] in ("order", "batchModify"):
            _state["orders"] += 1
            if not _protective_order(message):
                _state["entered"] = True
        permit = reply.get("permit")
        return permit if isinstance(permit, int) else 0


def _done(host, permit, status, retry_after, rows):
    with _lock:
        if status == 429:
            _note_pause(host, PAUSE_S)
        if not permit or _state["sock"] is None:
            return
        try:
            _state["sock"].settimeout(MANDATORY_REPLY_S)
            _send_line({"m": "done", "permit": permit, "status": status, "retry_after": str(retry_after or "")[:100], "rows": rows})
        except OSError as exc:
            _lose(f"the request channel broke: {exc}")


def preflight(requests_planned):
    with _lock:
        host = _host_of(requests_planned[0]["url"]) if requests_planned else ""
        if not host or not _metered(requests_planned[0]["url"]):
            return
        plan = []
        for item in requests_planned:
            entry = {k: v for k, v in item.items() if k != "url"}
            entry["host"] = host
            plan.append(entry)
        mandatory = _mandatory(plan[0])
        try:
            if _connect() is None:
                return
            reply = _call({"m": "preflight", "plan": plan}, MANDATORY_REPLY_S + len(plan) if mandatory else ORDINARY_REPLY_S)
        except _ChannelLost as exc:
            if mandatory or _unshared():
                return
            raise HLRequestNotSent("channel_lost", str(exc)) from exc
        if reply.get("ok") is not True:
            _raise_refusal(host, reply)


def _row_count(body):
    try:
        rows = json.loads(body)
    except (ValueError, TypeError, UnicodeDecodeError):
        return -1
    return len(rows) if isinstance(rows, list) else -1


class _Covered:
    def __enter__(self):
        _local.covered = getattr(_local, "covered", 0) + 1

    def __exit__(self, *exc):
        _local.covered -= 1


def _wrap_requests_adapters(module):
    adapter_cls = module.HTTPAdapter
    original = adapter_cls.send
    if getattr(original, _MARK, False):
        return

    def send(self, request, *args, **kwargs):
        host = _metered(request.url)
        if not host:
            return original(self, request, *args, **kwargs)
        message = _describe(host, request.url, request.body if isinstance(request.body, (str, bytes)) else None)
        permit = _admit(message)
        status, retry_after, rows = 0, "", -1
        try:
            with _Covered():
                response = original(self, request, *args, **kwargs)
                status, retry_after = response.status_code, response.headers.get("Retry-After", "")
                streamed = kwargs.get("stream", args[0] if args else False)
                if status == 200 and message["type"] in ROW_TYPES and not streamed:
                    rows = _row_count(response.content)
            return response
        finally:
            _done(host, permit, status, retry_after, rows)

    setattr(send, _MARK, True)
    send.__wrapped__ = original
    adapter_cls.send = send


def _wrap_urllib_request(module):
    opener_cls = module.OpenerDirector
    original = opener_cls.open
    if getattr(original, _MARK, False):
        return

    def open_metered(self, fullurl, data=None, *args, **kwargs):
        url = fullurl if isinstance(fullurl, str) else getattr(fullurl, "full_url", "")
        host = _metered(url)
        if not host:
            return original(self, fullurl, data, *args, **kwargs)
        body = data if data is not None else getattr(fullurl, "data", None)
        message = _describe(host, url, body if isinstance(body, (str, bytes)) else None)
        permit = _admit(message)
        status, retry_after, rows = 0, "", -1
        try:
            with _Covered():
                try:
                    response = original(self, fullurl, data, *args, **kwargs)
                except module.HTTPError as exc:
                    status, retry_after = exc.code, exc.headers.get("Retry-After", "") if exc.headers else ""
                    raise
                status, retry_after = response.status, response.headers.get("Retry-After", "")
                if status == 200 and message["type"] in ROW_TYPES:
                    rows = _buffered_rows(response)
            return response
        finally:
            _done(host, permit, status, retry_after, rows)

    setattr(open_metered, _MARK, True)
    open_metered.__wrapped__ = original
    opener_cls.open = open_metered


def _buffered_rows(response):
    import http.client

    if not isinstance(response, http.client.HTTPResponse):
        return -1
    body = response.read(MAX_PROTECTIVE_BODY)
    response.fp = io.BytesIO(body)
    response.chunked, response.length = False, len(body)
    return _row_count(body)


_HOOKS = {"requests.adapters": _wrap_requests_adapters, "urllib.request": _wrap_urllib_request}


class _HookedLoader:
    def __init__(self, loader, hook):
        self._loader = loader
        self._hook = hook

    def create_module(self, spec):
        create = getattr(self._loader, "create_module", None)
        return create(spec) if create is not None else None

    def exec_module(self, module):
        self._loader.exec_module(module)
        self._hook(module)

    def __getattr__(self, name):
        return getattr(self._loader, name)


class _PostImportFinder:
    def find_spec(self, name, path=None, target=None):
        hook = _HOOKS.get(name)
        if hook is None:
            return None
        for finder in sys.meta_path:
            find = None if finder is self else getattr(finder, "find_spec", None)
            spec = find(name, path, target) if find is not None else None
            if spec is not None:
                if spec.loader is not None and hasattr(spec.loader, "exec_module"):
                    spec.loader = _HookedLoader(spec.loader, hook)
                return spec
        return None


_installed = {"wrappers": False, "audit": False}


def install():
    with _lock:
        if _installed["wrappers"]:
            return
        _installed["wrappers"] = True
        _adopt_descriptor()
        for name, hook in _HOOKS.items():
            module = sys.modules.get(name)
            if module is not None:
                hook(module)
        sys.meta_path.insert(0, _PostImportFinder())


def _audit(event, args):
    if event not in ("socket.getaddrinfo", "socket.connect") or getattr(_local, "covered", 0) > 0 or getattr(_local, "auditing", False):
        return
    if event == "socket.getaddrinfo":
        name, port = args[0], args[1]
    else:
        address = args[1]
        if not isinstance(address, tuple) or len(address) < 2:
            return
        name, port = address[0], address[1]
    if isinstance(name, bytes):
        name = name.decode("idna", "replace")
    if not isinstance(name, str):
        return
    _local.auditing = True
    try:
        _check_uncovered(name.lower().rstrip("."), port)
    finally:
        _local.auditing = False


def _check_uncovered(name, port):
    with _lock:
        try:
            hello = _connect()
        except _ChannelLost:
            hello = None
        for host in hello["hosts"] if hello else OFFICIAL_HOSTS:
            parts = urlsplit(host)
            if parts.hostname != name or parts.port and str(port) not in (str(parts.port), "None"):
                continue
            if _unshared() or hello is None and not _state["lost"]:
                return
            if not _mandatory({"kind": "info", "type": "uncovered"}):
                raise HLRequestNotSent("uncovered", f"this program opens its own connection to {host}, which shared request accounting cannot admit")
            try:
                reply = _call({"m": "uncovered", "host": host}, MANDATORY_REPLY_S)
            except _ChannelLost:
                return
            if reply.get("ok") is not True:
                _raise_refusal(host, reply)
            return


def install_audit():
    with _lock:
        if _installed["audit"]:
            return
        _installed["audit"] = True
        sys.addaudithook(_audit)

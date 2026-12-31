import atexit
import collections
import hashlib
import json
import os
import subprocess

import numpy as np
import pandas as pd

ENGINES = ("python", "go")
ENGINE_ENV = "GO_TRADER_STRATEGY_ENGINE"
BINARY_ENV = "GO_TRADER_SCHEDULER_BIN"
ENGINE_ATTR = "strategy_engine"
PROTOCOL = 1
MAX_FRAMES = 32

_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
_CATALOG = os.path.join(_ROOT, "scheduler", "strategyengine", "catalog.json")


class EngineUnavailable(RuntimeError):
    pass


class MixedEngines(RuntimeError):
    pass


def current_engine() -> str:
    engine = os.environ.get(ENGINE_ENV, "").strip().lower() or "python"
    if engine not in ENGINES:
        raise EngineUnavailable(f"{ENGINE_ENV}={engine!r} is not one of {list(ENGINES)}")
    return engine


def binary_path() -> str:
    return os.path.abspath(os.environ.get(BINARY_ENV) or os.path.join(_ROOT, "go-trader"))


def _build(path: str) -> str:
    return f"build it with: go -C scheduler build -o {path} ."


def scheduler_binary() -> str:
    path = binary_path()
    if not os.path.isfile(path) or not os.access(path, os.X_OK):
        raise EngineUnavailable(f"the go strategy engine needs a scheduler binary at {path} ({BINARY_ENV} names another one); {_build(path)}")
    return path


def _sha256(path: str) -> str:
    with open(path, "rb") as fh:
        return hashlib.file_digest(fh, "sha256").hexdigest()


def _json_default(value):
    if isinstance(value, np.generic):
        return value.item()
    raise TypeError(f"{type(value).__name__} is not a JSON parameter value")


class GoEngine:
    """One `strategy-eval --serve` process. It keeps the newest frames, so many parameter sets for one frame send that frame once."""

    def __init__(self):
        path = scheduler_binary()
        self.pid = os.getpid()
        self.binary_sha256 = _sha256(path)
        self.frames: collections.OrderedDict = collections.OrderedDict()
        self.next_id = 1
        self.process = subprocess.Popen([path, "strategy-eval", "--serve"], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        atexit.register(self.close)
        try:
            self.hello = json.loads(self.process.stdout.readline() or b"null") or {}
        except ValueError:
            self.hello = {}
        if self.hello.get("protocol") != PROTOCOL:
            self.close()
            raise EngineUnavailable(f"{path} does not support strategy-eval --serve protocol {PROTOCOL}; {_build(path)}")
        if self.hello["catalog_sha256"] != _sha256(_CATALOG):
            self.close()
            raise EngineUnavailable(f"{path} was built from another strategy catalog than this checkout; {_build(path)}")

    def close(self) -> None:
        if os.getpid() == self.pid and self.process.poll() is None:
            self.process.stdin.close()
            try:
                self.process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.process.kill()

    def _call(self, header: dict, body: bytes = b"") -> tuple:
        try:
            self.process.stdin.write(json.dumps(header, default=_json_default, allow_nan=False, separators=(",", ":")).encode("utf-8") + b"\n" + body)
            self.process.stdin.flush()
            line = self.process.stdout.readline()
        except (BrokenPipeError, ValueError) as exc:
            if self.process.poll() is None:
                raise
            line, reason = b"", str(exc)
        else:
            reason = "its output ended"
        if not line:
            raise EngineUnavailable(f"the go strategy engine stopped ({reason}); exit code {self.process.poll()}")
        answer = json.loads(line)
        columns = {}
        for name in answer.get("numbers") or ():
            raw = self.process.stdout.read(8 * answer["rows"])
            if len(raw) != 8 * answer["rows"]:
                raise EngineUnavailable("the go strategy engine stopped inside an answer")
            columns[name] = np.frombuffer(raw, dtype="<f8").copy()
        return answer, columns

    def _load(self, df: pd.DataFrame) -> int:
        extra = [c for c in self.hello["extra_columns"] if c in df.columns]
        body = np.concatenate([_times_ms(df), *(pd.to_numeric(df[c], errors="coerce").to_numpy(dtype="<f8")
                                                for c in ("open", "high", "low", "close", "volume", *extra))]).tobytes()
        header = {"rows": len(df), "columns": extra, "timing": _timing(df)}
        key = hashlib.blake2b(body + json.dumps(header).encode("utf-8")).digest()
        if key in self.frames:
            self.frames.move_to_end(key)
            return self.frames[key]
        if len(self.frames) >= MAX_FRAMES:
            _, old = self.frames.popitem(last=False)
            self._call({"drop": old})
        frame = self.next_id
        self.next_id += 1
        answer, _ = self._call({"frame": frame, **header}, body)
        if answer.get("error"):
            raise EngineUnavailable(f"the go strategy engine refuses this candle frame: {answer['error']}")
        self.frames[key] = frame
        return frame

    def evaluate(self, platform: str, name: str, df: pd.DataFrame, params: dict) -> pd.DataFrame:
        if name not in self.hello["strategies"]:
            raise EngineUnavailable(f"{name} has no Go version; run it with the python engine")
        answer, columns = self._call({"strategy": name, "platform": platform, "on": self._load(df), "params": params})
        if answer.get("error"):
            raise ValueError(answer["error"])
        result = df.copy()
        signal = columns.pop("signal")
        whole = np.isfinite(signal).all() and (signal == np.trunc(signal)).all()
        for column, values in columns.items():
            result[column] = values
        for column, values in (answer.get("text") or {}).items():
            result[column] = np.array(values, dtype=object)
        result["signal"] = signal.astype(np.int64) if whole else signal
        result.attrs[ENGINE_ATTR] = self.identity
        return result

    @property
    def identity(self) -> dict:
        return {"engine": "go", "version": self.hello["version"], "source_commit": self.hello["source_commit"], "binary_sha256": self.binary_sha256}


def _times_ms(df: pd.DataFrame) -> np.ndarray:
    if isinstance(df.index, pd.DatetimeIndex):
        index = df.index
        if index.tz is not None:
            index = index.tz_convert("UTC").tz_localize(None)
        if index.hasnans:
            raise EngineUnavailable("the go strategy engine refuses a candle index with a missing time")
        return index.as_unit("ms").asi8.astype("<f8")
    if "timestamp" in df.columns:
        return pd.to_numeric(df["timestamp"], errors="coerce").to_numpy(dtype="<f8")
    raise EngineUnavailable("the go strategy engine needs a DatetimeIndex or a timestamp column")


def _timing(df: pd.DataFrame) -> dict:
    from closed_bar import (FRAME_DECISION_TIME_ATTR, FRAME_INTERVAL_ATTR, FRAME_RECEIVED_ORDER_DEFECTS_ATTR, FRAME_TIMESTAMP_KIND_ATTR)
    names = {"interval_ms": FRAME_INTERVAL_ATTR, "timestamp_kind": FRAME_TIMESTAMP_KIND_ATTR,
             "received_order_defect_ms": FRAME_RECEIVED_ORDER_DEFECTS_ATTR, "decision_time": FRAME_DECISION_TIME_ATTR}
    timing = {key: df.attrs[attr] for key, attr in names.items() if df.attrs.get(attr) is not None}
    return {**timing, "no_time_zone": isinstance(df.index, pd.DatetimeIndex) and df.index.tz is None}


_go = None


def go_engine() -> GoEngine:
    global _go
    if _go is None or _go.pid != os.getpid():
        _go = GoEngine()
    return _go


class GoRegistry:
    """The Python registry module, with the strategies evaluated in Go."""

    def __init__(self, module, platform: str):
        self._module, self._platform = module, platform

    def __getattr__(self, name):
        return getattr(self._module, name)

    def apply_strategy(self, name: str, df: pd.DataFrame, params=None) -> pd.DataFrame:
        from strategy_composition import strip_unsupported_position_context
        entry = self._module.get_strategy(name)
        merged = strip_unsupported_position_context(entry["fn"], {**entry["default_params"], **(params or {})})
        return go_engine().evaluate(self._platform, name, df, merged)


def engine_identity() -> dict:
    """The engine of the strategies that this process loads with `load_registry`. The report of a tool carries it."""
    return {"engine": "python"} if current_engine() == "python" else go_engine().identity


def frame_engine(df: pd.DataFrame) -> dict:
    """The engine that made the signals of this frame. Only the Go engine marks its frames."""
    return df.attrs.get(ENGINE_ATTR) or {"engine": "python"}


def evidence_engine(payload) -> str:
    """The engine of saved evidence. Evidence from before this record is Python."""
    identity = payload.get("strategy_engine") if isinstance(payload, dict) else None
    return (identity or {}).get("engine") or "python"


def require_same_engine(what: str, found: str, allow_mixed: bool = False) -> None:
    engine = current_engine()
    if found != engine and not allow_mixed:
        raise MixedEngines(f"{what} uses the {found} strategy engine, and this run uses {engine}; use --engine {found}, or --allow-mixed-engines "
                           "to compare the two on purpose")


def configured_engines(config_path, cfg, strategy_ids) -> dict:
    """The engine that a backtest of this config uses for each strategy. A Hyperliquid perps or manual strategy takes the engine that evaluates it
    in the scheduler: Go is the default, and only the scheduler knows when a strategy falls back to Python, so its binary answers for each config
    that can run Go. Each other strategy uses Python, also a Binance US spot strategy that the scheduler runs on Go."""
    cfg = cfg if isinstance(cfg, dict) else {}
    named = {sc["id"]: str(sc.get("strategy_engine") or cfg.get("strategy_engine") or "go").strip().lower()
             for sc in cfg.get("strategies") or [] if isinstance(sc, dict) and sc.get("id") in strategy_ids
             and str(sc.get("platform") or "hyperliquid").strip() == "hyperliquid" and sc.get("type") in ("perps", "manual")}
    if "go" not in named.values() or str(cfg.get("market_feed") or "").strip() not in ("websocket", "shared"):
        return {sid: "python" for sid in strategy_ids}
    path = scheduler_binary()
    done = subprocess.run([path, "strategy-eval", "--engines", str(config_path)], capture_output=True, text=True)
    if done.returncode:
        raise EngineUnavailable(f"{path} gives no strategy engine for {config_path}: {done.stderr.strip()[-2000:]}")
    engines = json.loads(done.stdout)
    return {sid: "go" if sid in named and engines.get(sid) == "go" else "python" for sid in strategy_ids}


def add_engine_arguments(parser) -> None:
    parser.add_argument("--engine", choices=ENGINES, default=None,
                        help="Strategy engine: 'python' (default) or 'go' (the engine of the scheduler; needs a built binary). "
                             "With --config the default is the scheduler engine of a Hyperliquid perps or manual strategy, and python for each other "
                             f"strategy, Binance US spot included. {ENGINE_ENV} sets it for each tool.")
    parser.add_argument("--allow-mixed-engines", action="store_true", default=False,
                        help="Allow a run, or a comparison with saved evidence, that uses another strategy engine.")


def engines_for(args, config_path=None, cfg=None, strategy_ids=()) -> dict:
    """The engine of each strategy: the option, then the environment, then the config."""
    chosen = args.engine or (current_engine() if os.environ.get(ENGINE_ENV) else None)
    if chosen and args.allow_mixed_engines:
        return {sid: chosen for sid in strategy_ids}
    engines = configured_engines(config_path, cfg, strategy_ids)
    for sid, engine in engines.items():
        if chosen and engine != chosen:
            raise MixedEngines(f"a backtest of this config uses the {engine} strategy engine for {sid}, and this run uses {chosen}; use --engine "
                               f"{engine}, or --allow-mixed-engines to use the other engine on purpose. Only a Hyperliquid perps or manual strategy "
                               "takes the scheduler engine; each other strategy, Binance US spot included, uses python")
    return engines


def set_engine(engine: str) -> None:
    if engine != current_engine():
        os.environ[ENGINE_ENV] = engine


def use_engine(engine: str) -> None:
    """Choose the engine of the next `load_registry` calls and of the child processes."""
    set_engine(engine)
    if engine == "go":
        go_engine()
    if engine == "go" or os.environ.get(ENGINE_ENV):
        print(f"  Strategy engine: {json.dumps(engine_identity(), sort_keys=True)}")


def select_engine(args, config_path=None, cfg=None, strategy_id=None) -> None:
    engines = engines_for(args, config_path, cfg, [strategy_id]) if cfg else {}
    use_engine(engines.get(strategy_id) or args.engine or current_engine())

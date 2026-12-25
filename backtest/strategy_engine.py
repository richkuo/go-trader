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
        path = binary_path()
        build = f"build it with: go -C scheduler build -o {path} ."
        if not os.path.isfile(path) or not os.access(path, os.X_OK):
            raise EngineUnavailable(f"the go strategy engine needs a scheduler binary at {path} ({BINARY_ENV} names another one); {build}")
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
            raise EngineUnavailable(f"{path} does not support strategy-eval --serve protocol {PROTOCOL}; {build}")
        if self.hello["catalog_sha256"] != _sha256(_CATALOG):
            self.close()
            raise EngineUnavailable(f"{path} was built from another strategy catalog than this checkout; {build}")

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
            raise ValueError(f"the go strategy engine refuses this candle frame: {answer['error']}")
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
        return result


def _times_ms(df: pd.DataFrame) -> np.ndarray:
    if isinstance(df.index, pd.DatetimeIndex):
        index = df.index
        if index.tz is not None:
            index = index.tz_convert("UTC").tz_localize(None)
        if index.hasnans:
            raise ValueError("the candle index has a missing time")
        return index.as_unit("ms").asi8.astype("<f8")
    if "timestamp" in df.columns:
        return pd.to_numeric(df["timestamp"], errors="coerce").to_numpy(dtype="<f8")
    raise ValueError("the go strategy engine needs a DatetimeIndex or a timestamp column")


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
    """Which code evaluated the strategies of this process. Saved evidence carries it."""
    if current_engine() == "python":
        return {"engine": "python"}
    engine = go_engine()
    return {"engine": "go", "version": engine.hello["version"], "source_commit": engine.hello["source_commit"], "binary_sha256": engine.binary_sha256}


def evidence_engine(payload) -> str:
    """The engine of saved evidence. Evidence from before this record is Python."""
    identity = payload.get("strategy_engine") if isinstance(payload, dict) else None
    return (identity or {}).get("engine") or "python"


def require_same_engine(what: str, found: str, allow_mixed: bool = False) -> None:
    engine = current_engine()
    if found != engine and not allow_mixed:
        raise MixedEngines(f"{what} uses the {found} strategy engine, and this run uses {engine}; use --engine {found}, or --allow-mixed-engines "
                           "to compare the two on purpose")


def configured_engine(cfg: dict, strategy_id) -> str:
    """The engine that evaluates this strategy in the scheduler: Go only for a Hyperliquid paper check in `go` mode."""
    for sc in (cfg or {}).get("strategies") or []:
        if not isinstance(sc, dict) or sc.get("id") != strategy_id:
            continue
        args = [str(a) for a in sc.get("args") or []]
        live = any(a == "--mode=live" or (a == "--mode" and args[i + 1:i + 2] == ["live"]) for i, a in enumerate(args))
        mode = str(sc.get("strategy_engine") or cfg.get("strategy_engine") or "").strip().lower()
        if mode == "go" and not live and sc.get("platform") == "hyperliquid" and sc.get("type") in ("perps", "manual"):
            return "go"
    return "python"


def add_engine_arguments(parser) -> None:
    parser.add_argument("--engine", choices=ENGINES, default=None,
                        help="Strategy engine: 'python' (default) or 'go' (the engine of the scheduler; needs a built binary). "
                             f"With --config the default is the engine that the config gives the strategy. {ENGINE_ENV} sets it for each tool.")
    parser.add_argument("--allow-mixed-engines", action="store_true", default=False,
                        help="Allow a run, or a comparison with saved evidence, that uses another strategy engine.")


def select_engine(args, cfg: dict = None, strategy_ids=()) -> str:
    """Choose the engine of this process and its children: the option, then the environment, then the config."""
    wanted = {configured_engine(cfg, sid) for sid in strategy_ids} if cfg else set()
    chosen = args.engine or (current_engine() if os.environ.get(ENGINE_ENV) else None)
    if chosen is None:
        if len(wanted) > 1 and not args.allow_mixed_engines:
            raise MixedEngines("the selected strategies run on different strategy engines; select them separately, or set --engine and --allow-mixed-engines")
        chosen = wanted.pop() if len(wanted) == 1 else "python"
    if chosen != current_engine():
        os.environ[ENGINE_ENV] = chosen
    for engine in sorted(wanted):
        require_same_engine("the config", engine, args.allow_mixed_engines)
    if chosen == "go":
        go_engine()
        print(f"  Strategy engine: {json.dumps(engine_identity(), sort_keys=True)}")
    return chosen

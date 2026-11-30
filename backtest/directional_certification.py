from __future__ import annotations

import json
import os
import re
import sys
from datetime import datetime, timezone
from typing import Optional

# Go time.Time rejects a timestamp with no seconds and accepts fractional
# seconds plus a numeric offset. Python fromisoformat accepts the short form.
_RFC3339_RE = re.compile(
    r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$"
)

DEFAULT_CERT_PATH = "backtest/research/regime_directional_certifications.json"
CERT_PATH_ENV = "GO_TRADER_DIRECTIONAL_CERT_PATH"


def normalize_cert_asset(symbol: str) -> str:
    s = (symbol or "").strip().upper()
    if not s:
        return ""
    for sep in ("/", ":", "-", "_"):
        i = s.find(sep)
        if i > 0:
            s = s[:i]
            break
    return s


def _cert_key(asset: str, timeframe: str, classifier: str) -> str:
    return (
        f"{normalize_cert_asset(asset)}|"
        f"{(timeframe or '').strip()}|"
        f"{(classifier or '').strip().lower()}"
    )


def cert_path(path: Optional[str] = None) -> str:
    if path:
        return path
    env = os.environ.get(CERT_PATH_ENV, "").strip()
    return env or DEFAULT_CERT_PATH


_CERT_TOP_KEYS = {
    "schema_version", "generated_at", "generator", "source_evidence",
    "criteria", "default_ttl_days", "certified",
}
_CERT_ENTRY_KEYS = {
    "asset", "timeframe", "classifier", "generated_at", "expires_at", "states", "window",
}
_CERT_WINDOW_KEYS = {"classifier", "period", "adx_threshold", "thresholds"}
_WINDOW_KEY_SEP = "|window="


def window_qualifier(spec, default_adx_threshold: float = 20.0) -> str:
    """Canonical text for a resolved period-only window, mirroring Go resolvedForEmit.

    Returns "" for a span window or a spec that cannot be normalized.
    """
    if isinstance(spec, int) and not isinstance(spec, bool):
        spec = {"classifier": "adx", "period": spec}
    if not isinstance(spec, dict) or "span" in spec:
        return ""
    period = spec.get("period")
    if type(period) is not int or period < 2:
        return ""
    classifier = str(spec.get("classifier") or "adx").strip().lower() or "adx"
    if classifier == "adx":
        th = spec.get("adx_threshold")
        th = float(th) if isinstance(th, (int, float)) and not isinstance(th, bool) and th > 0 else float(default_adx_threshold or 20.0)
        return f"adx|{period}|{th!r}"
    if classifier == "composite":
        from regime import normalize_composite_thresholds
        th = normalize_composite_thresholds(spec.get("thresholds") or {})
        parts = ",".join(f"{k}={float(th[k])!r}" for k in sorted(th))
        return f"composite|{period}|{parts}"
    return ""
_CERT_DIRECTIONS = {"long", "short"}


class CertificationInvalid(ValueError):
    """The artifact is not a set Go would load. The whole file is rejected."""


def _optional_string(data: dict, key: str) -> None:
    if key not in data or data[key] is None:
        return
    if not isinstance(data[key], str):
        raise CertificationInvalid(f"{key} must be a string")


def _optional_int(data: dict, key: str) -> None:
    if key not in data or data[key] is None:
        return
    if type(data[key]) is not int:
        raise CertificationInvalid(f"{key} must be an integer")


def parse_certifications_strict(data: dict) -> dict:
    """Load a certification artifact the way parseDirectionalCertSet does.

    A malformed entry rejects the whole artifact. JSON null leaves a Go
    scalar at its zero value, and an empty timestamp does not. State
    directions must be the exact strings long and short.
    """
    if not isinstance(data, dict):
        raise CertificationInvalid("certification artifact must be a JSON object")
    unknown = sorted(set(data) - _CERT_TOP_KEYS)
    if unknown:
        raise CertificationInvalid(f"unknown certification keys: {unknown}")
    version = data.get("schema_version")
    if type(version) is not int or version != 1:
        raise CertificationInvalid(
            f"unsupported schema_version {version!r} (want 1)")
    _optional_time(data, "generated_at")
    _optional_string(data, "generator")
    _optional_string(data, "source_evidence")
    if "criteria" in data and data["criteria"] is not None and not isinstance(data["criteria"], dict):
        raise CertificationInvalid("criteria must be an object")
    _optional_int(data, "default_ttl_days")
    entries = data.get("certified", [])
    if entries is None:
        entries = []
    if not isinstance(entries, list):
        raise CertificationInvalid("certified must be a list")
    out = {}
    for i, entry in enumerate(entries):
        if not isinstance(entry, dict):
            raise CertificationInvalid(f"certified[{i}] must be an object")
        extra = sorted(set(entry) - _CERT_ENTRY_KEYS)
        if extra:
            raise CertificationInvalid(f"certified[{i}] has unknown keys: {extra}")
        for key in ("asset", "timeframe", "classifier"):
            if key in entry and entry[key] is not None and not isinstance(entry[key], str):
                raise CertificationInvalid(f"certified[{i}].{key} must be a string")
        asset = normalize_cert_asset(entry.get("asset") if isinstance(entry.get("asset"), str) else "")
        timeframe = str(entry.get("timeframe") or "").strip() if isinstance(entry.get("timeframe"), str) else ""
        classifier = str(entry.get("classifier") or "").strip().lower() if isinstance(entry.get("classifier"), str) else ""
        if not asset or not timeframe or not classifier:
            raise CertificationInvalid(
                f"certified[{i}] missing asset/timeframe/classifier")
        generated = None
        if "generated_at" in entry and entry["generated_at"] is not None:
            generated = _require_cert_time(entry["generated_at"], f"certified[{i}].generated_at")
        expires = None
        if "expires_at" in entry and entry["expires_at"] is not None:
            expires = _require_cert_time(entry["expires_at"], f"certified[{i}].expires_at")
        states = entry.get("states")
        if states is None:
            states = {}
        if not isinstance(states, dict):
            raise CertificationInvalid(f"certified[{i}].states must be an object")
        clean = {}
        for label, direction in states.items():
            if not isinstance(direction, str) or direction not in _CERT_DIRECTIONS:
                raise CertificationInvalid(
                    f"certified[{i}].states[{label!r}] must be 'long' or 'short' "
                    f"(got {direction!r})")
            clean[str(label)] = direction
        key = _cert_key(asset, timeframe, classifier)
        window = entry.get("window")
        if window is not None:
            if not isinstance(window, dict) or sorted(set(window) - _CERT_WINDOW_KEYS):
                raise CertificationInvalid(f"certified[{i}].window must be a period-only window object")
            if str(window.get("classifier") or "adx").strip().lower() != classifier:
                raise CertificationInvalid(f"certified[{i}].window classifier does not match classifier {classifier!r}")
            qualifier = window_qualifier(window)
            if not qualifier:
                raise CertificationInvalid(f"certified[{i}].window must name a resolved period >= 2")
            key = key + _WINDOW_KEY_SEP + qualifier
        out[key] = {
            "asset": asset,
            "timeframe": timeframe,
            "classifier": classifier,
            "expires_at": expires.isoformat().replace("+00:00", "Z") if expires else "",
            "generated_at": generated.isoformat().replace("+00:00", "Z") if generated else "",
            "states": clean,
        }
    return out


def _optional_time(data: dict, key: str) -> None:
    if key not in data or data[key] is None:
        return
    _require_cert_time(data[key], key)


def _require_cert_time(value, label: str):
    if not isinstance(value, str) or _RFC3339_RE.fullmatch(value) is None:
        raise CertificationInvalid(f"{label} must be an RFC3339 timestamp")
    try:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as exc:
        raise CertificationInvalid(f"{label} is not a timestamp: {exc}") from exc
    if parsed.tzinfo is None:
        raise CertificationInvalid(f"{label} has no timezone")
    return parsed.astimezone(timezone.utc)


def load_certifications(path: Optional[str] = None) -> dict:
    p = cert_path(path)
    try:
        with open(p) as fh:
            data = json.load(fh)
    except FileNotFoundError:
        return {}
    except (ValueError, OSError) as exc:
        print(f"[#1085][WARN] directional certification artifact {p!r} unreadable "
              f"({exc}) — failing closed: directional policies run default-off.",
              file=sys.stderr)
        return {}
    if int(data.get("schema_version", 0)) != 1:
        print(f"[#1085][WARN] directional certification artifact {p!r} has "
              f"unsupported schema_version — failing closed.", file=sys.stderr)
        return {}
    out = {}
    for e in data.get("certified", []) or []:
        try:
            key = _cert_key(e["asset"], e["timeframe"], e["classifier"])
            if e.get("window") is not None:
                qualifier = window_qualifier(e["window"])
                if not qualifier:
                    raise TypeError("unresolved window")
                key = key + _WINDOW_KEY_SEP + qualifier
            out[key] = e
        except (KeyError, TypeError, ValueError):
            print(f"[#1085][WARN] skipping malformed certified entry in {p!r}.",
                  file=sys.stderr)
    return out


def _parse_expiry(value: str) -> Optional[datetime]:
    if not value:
        return None
    try:
        return datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError:
        return None


def _lookup_cert_match(certs: dict, asset: str, timeframe: str, classifier: str,
                       window: str = "", require_window: bool = False):
    """Mirror Go entryMatch. The branch is exact, legacy, other, or ""."""
    key = _cert_key(asset, timeframe, classifier)
    if window:
        entry = certs.get(key + _WINDOW_KEY_SEP + window)
        if entry:
            return entry, "exact"
    if require_window:
        return None, ""
    entry = certs.get(key)
    if entry:
        return entry, "legacy"
    qualified = [k for k in certs if k.startswith(key + _WINDOW_KEY_SEP)]
    if qualified:
        return certs.get(qualified[-1]), "other"
    return None, ""


def _lookup_cert_entry(certs: dict, asset: str, timeframe: str, classifier: str,
                       window: str = "", require_window: bool = False):
    """Mirror Go entryFor: a matching window-qualified entry first, then a legacy
    entry unless the configured window is a span."""
    entry, _branch = _lookup_cert_match(certs, asset, timeframe, classifier, window, require_window)
    return entry


def _cert_window_json(spec, default_adx_threshold: float = 20.0) -> str:
    """Compact window JSON in Go's resolvedForEmit field order."""
    if isinstance(spec, int) and not isinstance(spec, bool):
        spec = {"classifier": "adx", "period": spec}
    if not isinstance(spec, dict) or "span" in spec:
        return ""
    period = spec.get("period")
    if type(period) is not int or period < 2:
        return ""
    classifier = str(spec.get("classifier") or "adx").strip().lower() or "adx"

    def num(value: float):
        return int(value) if value == int(value) else value

    if classifier == "adx":
        th = spec.get("adx_threshold")
        th = float(th) if isinstance(th, (int, float)) and not isinstance(th, bool) and th > 0 else float(default_adx_threshold or 20.0)
        body = {"classifier": "adx", "period": period, "adx_threshold": num(th)}
    elif classifier == "composite":
        from regime import normalize_composite_thresholds
        th = normalize_composite_thresholds(spec.get("thresholds") or {})
        body = {"classifier": "composite", "period": period,
                "thresholds": {k: num(float(th[k])) for k in sorted(th)}}
    else:
        return ""
    return json.dumps(body, separators=(",", ":"))


def _other_window_note(entry: dict, configured, default_adx_threshold: float) -> str:
    recorded = _cert_window_json(entry.get("window"), default_adx_threshold)
    wanted = _cert_window_json(configured, default_adx_threshold)
    if not recorded or not wanted or recorded == wanted:
        return ""
    return f"certified on window {recorded}, configured window {wanted}"


def is_directional_certified(
    certs: dict, asset: str, timeframe: str, classifier: str,
    now: Optional[datetime] = None, *, window: str = "", require_window: bool = False,
) -> bool:
    entry = _lookup_cert_entry(certs, asset, timeframe, classifier, window, require_window)
    if not entry:
        return False
    exp = _parse_expiry(entry.get("expires_at", ""))
    if exp is not None:
        now = now or datetime.now(timezone.utc)
        if exp.tzinfo is None:
            exp = exp.replace(tzinfo=timezone.utc)
        if exp <= now:
            return False
    return True


def certified_states(
    certs: dict, asset: str, timeframe: str, classifier: str,
    now: Optional[datetime] = None, *, window: str = "", require_window: bool = False,
) -> Optional[dict]:
    entry = _lookup_cert_entry(certs, asset, timeframe, classifier, window, require_window)
    if not entry:
        return None
    exp = _parse_expiry(entry.get("expires_at", ""))
    if exp is not None:
        now = now or datetime.now(timezone.utc)
        if exp.tzinfo is None:
            exp = exp.replace(tzinfo=timezone.utc)
        if exp <= now:
            return None
    states = entry.get("states")
    return dict(states) if isinstance(states, dict) else {}


def backtest_classifier(regime_windows_spec: Optional[dict]) -> str:
    return "composite" if regime_windows_spec else "adx"


def _normalize_window_key(name: str) -> str:
    return (name or "").strip().lower()


def config_directional_classifier(regime_cfg: Optional[dict],
                                  sc: Optional[dict]) -> str:
    windows = (regime_cfg or {}).get("windows") or {}
    if not windows:
        return "adx"
    key = _normalize_window_key((sc or {}).get("regime_directional_window"))
    if key in ("", "default"):
        if "medium" in windows:
            key = "medium"
        else:
            names = sorted(_normalize_window_key(n) for n in windows)
            key = names[0] if names else ""
    for name, spec in windows.items():
        if _normalize_window_key(name) == key:
            if not isinstance(spec, dict):
                return "adx"
            c = str(spec.get("classifier") or "").strip().lower()
            return c or "adx"
    return "adx"


def directional_cert_identity(strategy: Optional[dict], regime: Optional[dict]) -> Optional[dict]:
    """Mirror scheduler directionalCertIdentity.

    Returns None when the asset or timeframe cannot be resolved. The classifier
    is the directional window's classifier, matching regimeClassifierForWindow.
    """
    from regime import classifier_for_window, resolve_strategy_regime_window

    args = (strategy or {}).get("args") or []
    if len(args) < 3:
        return None
    symbol = str(args[1] or "").strip()
    timeframe = str(args[2] or "").strip()
    if (not symbol or not timeframe or symbol.startswith("-")
            or timeframe.startswith("-")):
        return None
    override = str((regime or {}).get("timeframe") or "").strip().lower()
    if override:
        timeframe = override
    window = resolve_strategy_regime_window(strategy or {}, "directional", regime or {})
    classifier = classifier_for_window(regime or {}, window)
    asset = normalize_cert_asset(symbol)
    if not asset or not timeframe:
        return None
    qualifier, require_window = _directional_window_qualifier(strategy, regime, window)
    return {"asset": asset, "timeframe": timeframe, "classifier": classifier,
            "key": _cert_key(asset, timeframe, classifier),
            "window": qualifier, "require_window": require_window}


def _directional_window_qualifier(strategy: Optional[dict], regime: Optional[dict], window: str):
    from regime import resolve_regime_for_strategy
    windows = (regime or {}).get("windows") or {}
    configured = None
    resolved_key = None
    for name in windows:
        if _normalize_window_key(name) == _normalize_window_key(window):
            configured, resolved_key = windows[name], name
            break
    if resolved_key is None:
        return "", False
    require_window = isinstance(configured, str) or (isinstance(configured, dict) and "span" in configured)
    try:
        resolved = resolve_regime_for_strategy(regime or {}, strategy or {})
    except ValueError:
        return "", require_window
    spec = (resolved.get("windows") or {}).get(resolved_key)
    default_adx = (regime or {}).get("adx_threshold") or 20.0
    return window_qualifier(spec, float(default_adx)), require_window


def load_regime_side_artifact(path: Optional[str] = None) -> dict:
    p = cert_path(path)
    out = {"path": p, "state": "loaded", "detail": "", "table": {}, "generated_at": ""}
    try:
        with open(p, "rb") as fh:
            text = fh.read().decode("utf-8")
    except FileNotFoundError:
        out["state"] = "missing"
        return out
    except (OSError, UnicodeError) as exc:
        out["state"] = "unreadable"
        out["detail"] = str(exc)
        return out
    try:
        data = json.loads(text)
        out["table"] = parse_certifications_strict(data)
    except (ValueError, CertificationInvalid) as exc:
        out["state"] = "malformed"
        out["detail"] = str(exc)
        out["table"] = {}
        return out
    out["generated_at"] = str(data.get("generated_at") or "")
    return out


def regime_side_certification_context(strategy: Optional[dict], regime: Optional[dict], *,
                                      live: bool, artifact: Optional[dict] = None) -> dict:
    if not live:
        return {"context": "paper", "source": "paper"}
    identity = directional_cert_identity(strategy, regime)
    art = artifact if artifact is not None else load_regime_side_artifact()
    out = {"context": "live", "states": {}, "active_from": None, "expires_at": None,
           "cell": identity["key"] if identity else "",
           "source": f"{art.get('path')}:{art.get('state')}"}
    if identity is None:
        return out
    if identity.get("require_window"):
        out["window"] = identity.get("window") or ""
    table = art.get("table") or {}
    entry, branch = _lookup_cert_match(
        table, identity["asset"], identity["timeframe"], identity["classifier"],
        identity.get("window") or "", bool(identity.get("require_window")))
    if not entry:
        return out
    if branch == "other":
        from regime import resolve_regime_for_strategy, resolve_strategy_regime_window
        resolved = resolve_regime_for_strategy(regime or {}, strategy or {})
        window = resolve_strategy_regime_window(strategy or {}, "directional", resolved)
        spec = (resolved.get("windows") or {}).get(window)
        note = _other_window_note(entry, spec, float((regime or {}).get("adx_threshold") or 20.0))
        if note:
            out["window_note"] = note
    out["states"] = dict(entry.get("states") or {})
    out["expires_at"] = entry.get("expires_at") or None
    out["active_from"] = entry.get("generated_at") or art.get("generated_at") or None
    return out

import hashlib
import json

EXPORT_SCHEMA = "go-trader.booked-ledger"
SUPPORTED_EXPORT_VERSIONS = (1, 2, 3, 4, 5, 6, 7)
SOURCE_KIND_VERSION = 3
CONTROL_EVIDENCE_VERSION = 4
ENGINE_EVIDENCE_VERSION = 5
JOURNAL_PAIR_VERSION = 6
TRIM_EVIDENCE_VERSION = 7
SOURCE_CAPTURE = "capture_snapshot"
SOURCE_IN_PROCESS = "in_process_read"
SOURCE_KINDS = (SOURCE_CAPTURE, SOURCE_IN_PROCESS)
IN_PROCESS_UNSUPPORTED = "in_process_export_unsupported"

LEGACY_SECTIONS = (
    "schema", "schema_version", "inspected_revision", "capture_manifest_sha256", "time_basis",
    "timestamp_meanings", "selection", "capture", "snapshot_files", "current_effective_configuration",
    "events", "wallet_orphan_context",
)
V3_SECTIONS = (
    "schema", "schema_version", "source_kind", "source", "inspected_revision", "time_basis",
    "timestamp_meanings", "selection", "current_effective_configuration", "events", "wallet_orphan_context",
    "adopted_evidence",
)
V4_SECTIONS = V3_SECTIONS + ("control_evidence",)
V5_SECTIONS = V4_SECTIONS + ("engine_evidence",)
ENGINE_EVIDENCE_KEYS = ("status", "reason", "detail", "row_digests", "owner_key", "truncated", "max_changes", "chains", "changes", "rule")
ENGINE_CHAIN_KEYS = ("run_id", "chain_start_seq", "boundaries", "min_boundary_seq", "max_boundary_seq", "changes", "valid",
                     "invalid_reason", "first", "last")
ENGINE_RECORD_KEYS = ("row", "boundary")
ENGINE_SPAN_TABLE = "settings_journal_engine_spans"
TRIM_TABLE = "settings_journal_trims"
TRIM_SEQUENCES = ("segment_start_seq", "first_boundary_seq", "last_boundary_seq", "boundaries", "next_boundary_seq")
TRIM_COUNTS = ("control_spans", "engine_spans")
TRIM_TEXT = ("owner_key", "run_id", "first_boundary_at", "first_book_cash", "last_boundary_at", "last_book_cash",
             "last_boundary_digest", "next_boundary_at", "next_boundary_digest", "cutoff", "trimmed_at", "trimmed_by_run",
             "record_digest")
JOURNAL_DIGEST_PREFIX = "go-trader/settings-journal/v1/{table}\n"
CONTROL_EVIDENCE_KEYS = ("status", "reason", "detail", "row_digests", "owner_key", "truncated", "max_records",
                         "controls", "records", "rule")
CONTROL_RECORD_KEYS = ("row", "boundary", "binding")
CAPTURE_SOURCE_KEYS = ("capture_manifest_sha256", "capture", "snapshot_files")
IN_PROCESS_SOURCE_KEYS = ("partition", "source_role", "read_started_at", "read_completed_at", "consistency",
                          "owner_binding", "seal_binding", "diagnostics")
ADOPTED_EVIDENCE_KEYS = ("status", "reason", "detail", "binding", "row_digests", "file_id", "owner_binding",
                         "seal_binding", "owner", "revisions", "segments", "gaps", "cash_events", "cut_checks",
                         "segment_rule", "projection_rule")
JOURNAL_PAIR_KEYS = ("basis", "relation", "state_id", "journal_id", "append_seq", "append_head", "commit_run_id",
                     "commit_seq", "commit_id")
JOURNAL_PAIR_BASES = ("companion", "embedded", "none")
JOURNAL_PAIR_RELATIONS = ("acknowledged", "ahead_of_acknowledgement", "not_acknowledged_yet", "proven_prefix")
PAIRED_CONSISTENCY = "paired_read_transactions"
ADOPTED_STATUSES = ("available", "unavailable")


class ExportContractError(ValueError):
    def __init__(self, message: str, reason: str = "export_contract"):
        super().__init__(message)
        self.reason = reason


def canonical(obj) -> bytes:
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False,
                      allow_nan=False).encode("utf-8")


def sha256_hex(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def schema_version(doc: dict) -> int:
    return doc["schema_version"]


def export_sections(version: int) -> tuple:
    if version >= ENGINE_EVIDENCE_VERSION:
        return V5_SECTIONS
    if version >= CONTROL_EVIDENCE_VERSION:
        return V4_SECTIONS
    return V3_SECTIONS if version >= SOURCE_KIND_VERSION else LEGACY_SECTIONS


def source_kind(doc: dict) -> str:
    if schema_version(doc) < SOURCE_KIND_VERSION:
        return SOURCE_CAPTURE
    return doc["source_kind"]


def capture_source(doc: dict):
    if schema_version(doc) < SOURCE_KIND_VERSION:
        return {"capture_manifest_sha256": doc["capture_manifest_sha256"], "capture": doc["capture"],
                "snapshot_files": doc["snapshot_files"]}
    if doc["source_kind"] != SOURCE_CAPTURE:
        return None
    return doc["source"]


def capture_manifest_sha256(doc: dict):
    src = capture_source(doc)
    return None if src is None else src["capture_manifest_sha256"]


def capture_info(doc: dict):
    src = capture_source(doc)
    return None if src is None else src["capture"]


def snapshot_files(doc: dict):
    src = capture_source(doc)
    return None if src is None else src["snapshot_files"]


def adopted_evidence(doc: dict):
    if schema_version(doc) < SOURCE_KIND_VERSION:
        return None
    return doc["adopted_evidence"]


def adopted_evidence_sha256(doc: dict):
    ev = adopted_evidence(doc)
    return None if ev is None else sha256_hex(canonical(ev))


def control_evidence(doc: dict):
    if schema_version(doc) < CONTROL_EVIDENCE_VERSION:
        return None
    return doc["control_evidence"]


def control_evidence_sha256(doc: dict):
    ev = control_evidence(doc)
    return None if ev is None else sha256_hex(canonical(ev))


def engine_evidence(doc: dict):
    if schema_version(doc) < ENGINE_EVIDENCE_VERSION:
        return None
    return doc["engine_evidence"]


def engine_evidence_sha256(doc: dict):
    ev = engine_evidence(doc)
    return None if ev is None else sha256_hex(canonical(ev))


def journal_row_digest(table: str, row: dict) -> str:
    text = JOURNAL_DIGEST_PREFIX.format(table=table)
    for key in sorted(k for k in row if k != "record_digest"):
        raw = json.dumps(row[key], ensure_ascii=False, separators=(",", ":"))
        for char in "<>&\u2028\u2029":
            raw = raw.replace(char, f"\\u{ord(char):04x}")
        text += f"{key}={raw}\n"
    return sha256_hex(text.encode("utf-8"))


def _validate_engine_record(rec, label: str) -> None:
    if not isinstance(rec, dict) or set(rec) != set(ENGINE_RECORD_KEYS):
        raise ExportContractError(f"{label} must have exactly the keys {list(ENGINE_RECORD_KEYS)}")
    if not isinstance(rec["row"], dict) or (rec["boundary"] is not None and not isinstance(rec["boundary"], dict)):
        raise ExportContractError(f"{label} row or boundary is malformed")


def validate_engine_evidence(doc: dict) -> None:
    ev = doc.get("engine_evidence")
    if not isinstance(ev, dict) or set(ev) != set(ENGINE_EVIDENCE_KEYS):
        raise ExportContractError(f"export engine_evidence must have exactly the keys {list(ENGINE_EVIDENCE_KEYS)}")
    if ev["status"] not in ADOPTED_STATUSES:
        raise ExportContractError(f"export engine_evidence.status {ev['status']!r} is unknown")
    if ev["status"] == "unavailable" and not (isinstance(ev["reason"], str) and ev["reason"]):
        raise ExportContractError("export engine_evidence is unavailable without a reason")
    if not isinstance(ev["truncated"], bool):
        raise ExportContractError("export engine_evidence.truncated is not a boolean")
    if not isinstance(ev["chains"], list) or not isinstance(ev["changes"], list):
        raise ExportContractError("export engine_evidence.chains or changes is not a list")
    for i, chain in enumerate(ev["chains"]):
        label = f"export engine_evidence.chains[{i}]"
        if not isinstance(chain, dict) or set(chain) != set(ENGINE_CHAIN_KEYS):
            raise ExportContractError(f"{label} must have exactly the keys {list(ENGINE_CHAIN_KEYS)}")
        _validate_engine_record(chain["first"], f"{label}.first")
        _validate_engine_record(chain["last"], f"{label}.last")
    for i, rec in enumerate(ev["changes"]):
        _validate_engine_record(rec, f"export engine_evidence.changes[{i}]")


def validate_control_evidence(doc: dict) -> None:
    ev = doc.get("control_evidence")
    if not isinstance(ev, dict) or set(ev) != set(CONTROL_EVIDENCE_KEYS):
        raise ExportContractError(f"export control_evidence must have exactly the keys {list(CONTROL_EVIDENCE_KEYS)}")
    if ev["status"] not in ADOPTED_STATUSES:
        raise ExportContractError(f"export control_evidence.status {ev['status']!r} is unknown")
    if ev["status"] == "unavailable" and not (isinstance(ev["reason"], str) and ev["reason"]):
        raise ExportContractError("export control_evidence is unavailable without a reason")
    if not isinstance(ev["records"], list) or not isinstance(ev["controls"], list):
        raise ExportContractError("export control_evidence.records or controls is not a list")
    for i, rec in enumerate(ev["records"]):
        if not isinstance(rec, dict) or set(rec) != set(CONTROL_RECORD_KEYS):
            raise ExportContractError(f"export control_evidence.records[{i}] must have exactly the keys "
                                      f"{list(CONTROL_RECORD_KEYS)}")
        if not isinstance(rec["row"], dict) or (rec["boundary"] is not None and not isinstance(rec["boundary"], dict)):
            raise ExportContractError(f"export control_evidence.records[{i}] row or boundary is malformed")


def require_capture(doc: dict, label: str) -> None:
    kind = source_kind(doc)
    if kind != SOURCE_CAPTURE:
        raise ExportContractError(
            f"{label}: {IN_PROCESS_UNSUPPORTED}: source kind {kind!r} is not a verified capture; this tool reads "
            f"capture exports only", IN_PROCESS_UNSUPPORTED)


def check_version(doc, label: str) -> int:
    if not isinstance(doc, dict) or doc.get("schema") != EXPORT_SCHEMA:
        raise ExportContractError(f"{label}: schema must be {EXPORT_SCHEMA}")
    version = doc.get("schema_version")
    if isinstance(version, bool) or version not in SUPPORTED_EXPORT_VERSIONS:
        raise ExportContractError(
            f"{label}: export version {version!r} is not one of {list(SUPPORTED_EXPORT_VERSIONS)}")
    return version


def _is_count(value) -> bool:
    return isinstance(value, int) and not isinstance(value, bool) and value > 0


def adopted_evidence_keys(version: int) -> tuple:
    return (ADOPTED_EVIDENCE_KEYS + (("pair",) if version >= JOURNAL_PAIR_VERSION else ())
            + (("trims",) if version >= TRIM_EVIDENCE_VERSION else ()))


def validate_journal_trims(ev: dict) -> None:
    trims, owner = ev["trims"], ((ev["owner"] or {}).get("row") or {}).get("owner_key")
    if not isinstance(trims, list) or not trims:
        raise ExportContractError("export adopted_evidence.trims is not a list of removed ranges")
    for i, trim in enumerate(trims):
        label = f"export adopted_evidence.trims[{i}]"
        if not isinstance(trim, dict) or set(trim) != set(TRIM_SEQUENCES + TRIM_COUNTS + TRIM_TEXT):
            raise ExportContractError(f"{label} must have exactly the keys {list(TRIM_SEQUENCES + TRIM_COUNTS + TRIM_TEXT)}")
        if (not all(_is_count(trim[key]) for key in TRIM_SEQUENCES)
                or not all(trim[key] == 0 or _is_count(trim[key]) for key in TRIM_COUNTS)
                or not all(isinstance(trim[key], str) and trim[key] for key in TRIM_TEXT)):
            raise ExportContractError(f"{label} is malformed")
        if journal_row_digest(TRIM_TABLE, trim) != trim["record_digest"]:
            raise ExportContractError(f"{label} was altered")
        if owner is None or trim["owner_key"] != owner:
            raise ExportContractError(f"{label} belongs to another owner")
        first, last, following = trim["first_boundary_seq"], trim["last_boundary_seq"], trim["next_boundary_seq"]
        explained = following > last + 1 and first == trim["segment_start_seq"] and any(
            isinstance(gap, dict) and gap.get("run_id") == trim["run_id"] and gap.get("last_boundary_seq") == last
            for gap in ev["gaps"])
        if not trim["segment_start_seq"] <= first <= last or not (following == last + 1 or explained):
            raise ExportContractError(f"{label} names no closed range")


def validate_journal_pair(ev: dict) -> None:
    pair = ev["pair"]
    if not isinstance(pair, dict) or set(pair) != set(JOURNAL_PAIR_KEYS):
        raise ExportContractError(f"export adopted_evidence.pair must have exactly the keys {list(JOURNAL_PAIR_KEYS)}")
    basis = pair["basis"]
    if basis not in JOURNAL_PAIR_BASES:
        raise ExportContractError(f"export adopted_evidence.pair.basis {basis!r} is unknown")
    for key in ("relation", "state_id", "journal_id", "append_head", "commit_run_id", "commit_id"):
        if pair[key] is not None and not (isinstance(pair[key], str) and pair[key]):
            raise ExportContractError(f"export adopted_evidence.pair.{key} is malformed")
    for key in ("append_seq", "commit_seq"):
        if pair[key] is not None and not _is_count(pair[key]):
            raise ExportContractError(f"export adopted_evidence.pair.{key} is malformed")
    if len({pair[key] is None for key in ("commit_run_id", "commit_seq", "commit_id")}) != 1:
        raise ExportContractError("export adopted_evidence.pair names only a part of a state commit")
    if ev["status"] != "available":
        return
    if basis == "none":
        raise ExportContractError("export adopted_evidence is available without a journal")
    if basis == "companion" and (pair["relation"] not in JOURNAL_PAIR_RELATIONS or any(
            pair[key] is None for key in ("state_id", "journal_id", "append_seq", "append_head"))):
        raise ExportContractError("export adopted_evidence is available without a proven journal pair")


def validate_v3_source(doc: dict) -> None:
    kind = doc.get("source_kind")
    if kind not in SOURCE_KINDS:
        raise ExportContractError(f"export source_kind {kind!r} is not one of {list(SOURCE_KINDS)}")
    src = doc.get("source")
    keys = CAPTURE_SOURCE_KEYS if kind == SOURCE_CAPTURE else IN_PROCESS_SOURCE_KEYS
    if not isinstance(src, dict) or set(src) != set(keys):
        raise ExportContractError(f"export source for {kind} must have exactly the keys {list(keys)}")
    if kind == SOURCE_CAPTURE:
        if not isinstance(src["capture_manifest_sha256"], str) or len(src["capture_manifest_sha256"]) != 64:
            raise ExportContractError("export source.capture_manifest_sha256 is malformed")
        if not isinstance(src["capture"], dict) or not isinstance(src["snapshot_files"], list):
            raise ExportContractError("export source.capture or source.snapshot_files is malformed")
    else:
        if src["partition"] != doc["selection"].get("partition") or src["source_role"] != doc["selection"].get(
                "source_role"):
            raise ExportContractError("export in-process source disagrees with the selection")
        for key in ("read_started_at", "read_completed_at"):
            if not isinstance(src[key], str) or not src[key]:
                raise ExportContractError(f"export source.{key} is not a timestamp")
        if schema_version(doc) >= JOURNAL_PAIR_VERSION and src["consistency"] != PAIRED_CONSISTENCY:
            raise ExportContractError(f"export source.consistency {src['consistency']!r} is not {PAIRED_CONSISTENCY!r}")
    ev = doc.get("adopted_evidence")
    keys = adopted_evidence_keys(schema_version(doc))
    if not isinstance(ev, dict) or set(ev) != set(keys):
        raise ExportContractError(f"export adopted_evidence must have exactly the keys {list(keys)}")
    if ev["status"] not in ADOPTED_STATUSES:
        raise ExportContractError(f"export adopted_evidence.status {ev['status']!r} is unknown")
    if ev["status"] == "unavailable" and not (isinstance(ev["reason"], str) and ev["reason"]):
        raise ExportContractError("export adopted_evidence is unavailable without a reason")
    for key in ("revisions", "segments", "gaps", "cash_events", "cut_checks"):
        if not isinstance(ev[key], list):
            raise ExportContractError(f"export adopted_evidence.{key} is not a list")
    if kind == SOURCE_CAPTURE and ev["binding"] not in ("persisted_only",):
        raise ExportContractError("a capture export can carry persisted journal evidence only")
    if schema_version(doc) >= JOURNAL_PAIR_VERSION:
        validate_journal_pair(ev)
    if schema_version(doc) >= TRIM_EVIDENCE_VERSION:
        validate_journal_trims(ev)

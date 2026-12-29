#!/usr/bin/env python3
import argparse
import ast
import hashlib
import importlib.util
import json
import os
import pathlib
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
BASELINE = ROOT / "scripts" / "test_budget_baseline.json"
COMPOSITION = ROOT / "shared_tools" / "strategy_composition.py"
GO_ROOT = "scheduler"
PY_ROOTS = ["shared_tools", "shared_strategies", "platforms", "backtest", "shared_scripts", "scripts", ".github/scripts"]

WORDING_RULE = "wording_only_tests"
REFUSAL_GRID_RULE = "refusal_grid_tests"
CONTRACT_RULE = "contract_copy_tests"
RULES = (WORDING_RULE, REFUSAL_GRID_RULE, CONTRACT_RULE)
GO_LIMIT = "go_test_limit"
PY_LIMIT = "python_test_limit"
LIMITS = {GO_LIMIT: "Go", PY_LIMIT: "Python"}
KEYS = (*LIMITS, *RULES)
CONTRACT_MODULES = (
    "backtest/tests/test_strategy_backtest_contract.py",
    "shared_scripts/test_strategy_check_contract.py",
)

REFUSAL_CLASSES = ("explicit live mode", "missing mode", "invalid mode input", "invalid acknowledgement")
REFUSAL_GRID_MIN_CASES = 3
REFERENCE_TOKENS = ("--strategy-refs", "--open-strategy", "--close-strateg")
STRATEGY_SECTION = "SKILL.md section Add Or Change Strategies (no-edge registration step)"
CONTRACT_SECTION = "SKILL.md section Add Or Change Strategies (strategy contract suites)"
BUDGET_SECTION = "SKILL.md section Python CI and the test budget"
WRITE_COMMAND = "scripts/check_test_budget.py --write-baseline"
GO_READER = ("run", "-trimpath", "-buildvcs=false", "-mod=readonly", "./cmd/test-inventory")
GO_READER_SCHEMA = 1
GO_READER_KINDS = ("test", "fuzz", "runner")
GO_READER_TIMEOUT = 90
GIT_TIMEOUT = 10
REPLACED_NAMES = "REPLACED_PER_STRATEGY_TESTS"
NAME_DEPTH = 8

GO_FUNC = re.compile(r"^func (Test\w+)\(", re.M)
GO_WORDING = re.compile(r"strings\.(Contains|HasPrefix|HasSuffix|EqualFold)\(")
GO_ASSERT = re.compile(r"\bt\.(Fatal|Fatalf|Error|Errorf)\(")
PY_FUNC = re.compile(r"^(?:    )?def (test_\w+)\(", re.M)
PY_ASSERT = re.compile(r"^\s*assert\b")
PY_WORDING = re.compile(r'^\s*assert\s+(?:not\s+)?["\'][^"\']*["\']\s+(?:not\s+)?in\b')


class BudgetError(Exception):
    pass


def go_bodies(text):
    starts = [(m.start(), m.group(1)) for m in GO_FUNC.finditer(text)]
    for i, (start, name) in enumerate(starts):
        end = starts[i + 1][0] if i + 1 < len(starts) else len(text)
        yield name, text[start:end]


def py_bodies(text):
    starts = [(m.start(), m.group(1)) for m in PY_FUNC.finditer(text)]
    for i, (start, name) in enumerate(starts):
        end = starts[i + 1][0] if i + 1 < len(starts) else len(text)
        yield name, text[start:end]


def go_wording_only(body):
    lines = body.splitlines()
    asserts = [ln for ln in lines if GO_ASSERT.search(ln)]
    if not asserts:
        return False
    conds = [ln for ln in lines if re.match(r"\s*if\b", ln)]
    if not conds:
        return False
    return all(GO_WORDING.search(ln) for ln in conds)


def py_wording_only(body):
    asserts = [ln for ln in body.splitlines() if PY_ASSERT.match(ln)]
    if not asserts:
        return False
    return all(PY_WORDING.match(ln) for ln in asserts)


def load_composition():
    try:
        spec = importlib.util.spec_from_file_location("strategy_composition_for_test_budget", COMPOSITION)
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    except Exception as exc:
        raise BudgetError(f"cannot load the admission parser {COMPOSITION.relative_to(ROOT)}: {exc}") from exc
    return module


def refusal_class(composition, tokens):
    try:
        composition.admit_strategy_references(
            [composition.StrategyReference("open", "budget_probe")],
            composition.parse_raw_gate_mode(list(tokens)),
            composition.parse_allow_no_edge_tokens(list(tokens)),
            lambda _name: {"edge_status": composition.EDGE_STATUS_NO_EDGE},
        )
    except ValueError as exc:
        return next((c for c in REFUSAL_CLASSES if c in str(exc)), None)
    return None


class SourceModule:
    def __init__(self, path, text):
        self.path = path
        self.tree = ast.parse(text, filename=str(path))
        self.assignments = {}
        self.imports = {}
        for node in self.tree.body:
            if isinstance(node, ast.Assign) and len(node.targets) == 1 and isinstance(node.targets[0], ast.Name):
                self.assignments.setdefault(node.targets[0].id, []).append((node.lineno, node.value))
            elif isinstance(node, ast.AnnAssign) and isinstance(node.target, ast.Name) and node.value is not None:
                self.assignments.setdefault(node.target.id, []).append((node.lineno, node.value))
            elif isinstance(node, ast.ImportFrom) and node.module and not node.level:
                for alias in node.names:
                    self.imports[alias.asname or alias.name] = (node.module, alias.name)


class RefusalGridScanner:
    def __init__(self, modules, composition):
        self.modules = modules
        self.composition = composition

    def imported_module(self, module, dotted):
        rel = pathlib.Path(*dotted.split(".")).with_suffix(".py")
        for candidate in (module.path.parent / rel, ROOT / rel):
            found = self.modules.get(candidate)
            if found is not None:
                return found
        return None

    def resolve(self, module, node, before):
        for _ in range(NAME_DEPTH):
            if not isinstance(node, ast.Name):
                break
            bound = [value for lineno, value in module.assignments.get(node.id, []) if lineno < before]
            if bound:
                node = bound[-1]
                continue
            target = module.imports.get(node.id)
            source = self.imported_module(module, target[0]) if target else None
            if source is None:
                break
            module, node, before = source, ast.Name(id=target[1], ctx=ast.Load()), float("inf")
        return module, node, before

    def string_list(self, module, node, before):
        module, node, before = self.resolve(module, node, before)
        if not isinstance(node, (ast.List, ast.Tuple)):
            return None
        items = []
        for elt in node.elts:
            _, elt, _ = self.resolve(module, elt, before)
            if not (isinstance(elt, ast.Constant) and isinstance(elt.value, str)):
                return None
            items.append(elt.value)
        return items

    def references_strategy(self, module, node, before):
        module, node, before = self.resolve(module, node, before)
        if isinstance(node, (ast.Dict, ast.Call)):
            return True
        if isinstance(node, ast.Constant) and isinstance(node.value, str):
            return any(tok in node.value for tok in REFERENCE_TOKENS)
        if isinstance(node, (ast.List, ast.Tuple, ast.JoinedStr, ast.BinOp)):
            return any(self.references_strategy(module, child, before) for child in ast.iter_child_nodes(node))
        return False

    def case_elements(self, module, case, argcount, before):
        module, case, before = self.resolve(module, case, before)
        if isinstance(case, ast.Call) and _call_name(case.func) == "param":
            values = list(case.args)
        elif argcount == 1:
            values = [case]
        elif isinstance(case, (ast.Tuple, ast.List)):
            values = list(case.elts)
        else:
            return module, None, before
        if argcount == 1 and isinstance(case, ast.Call) and len(values) != 1:
            return module, None, before
        return module, values, before

    def is_refusal_case(self, module, case, argcount, before):
        module, elements, before = self.case_elements(module, case, argcount, before)
        if not elements:
            return False
        expected = set()
        token_lists = []
        for elt in elements:
            if self.references_strategy(module, elt, before):
                return False
            _, value, _ = self.resolve(module, elt, before)
            if isinstance(value, ast.Constant) and isinstance(value.value, str):
                expected.update(c for c in REFUSAL_CLASSES if c in value.value)
                continue
            tokens = self.string_list(module, elt, before)
            if tokens is not None:
                token_lists.append(tokens)
        if len(expected) != 1:
            return False
        want = next(iter(expected))
        return any(refusal_class(self.composition, tokens) == want for tokens in token_lists)

    def refusal_cases(self, module, decorator):
        if not (isinstance(decorator, ast.Call) and _call_name(decorator.func) == "parametrize"):
            return 0
        args = list(decorator.args)
        keywords = {kw.arg: kw.value for kw in decorator.keywords if kw.arg}
        argnames = args[0] if args else keywords.get("argnames")
        argvalues = args[1] if len(args) > 1 else keywords.get("argvalues")
        if argnames is None or argvalues is None:
            return 0
        argcount = _argcount(argnames)
        if argcount is None:
            return 0
        before = decorator.lineno
        values_module, values, values_before = self.resolve(module, argvalues, before)
        if not isinstance(values, (ast.List, ast.Tuple)):
            return 0
        return sum(1 for case in values.elts if self.is_refusal_case(values_module, case, argcount, values_before))

    def loop_refusal_cases(self, module, func):
        local = {}
        for node in ast.walk(func):
            if isinstance(node, ast.Assign) and len(node.targets) == 1 and isinstance(node.targets[0], ast.Name):
                local.setdefault(node.targets[0].id, []).append(node.value)
        counted = set()
        total = 0
        for node in ast.walk(func):
            if not isinstance(node, (ast.For, ast.AsyncFor, ast.comprehension)):
                continue
            source = node.iter
            if isinstance(source, ast.Name) and source.id in local:
                bound = [v for v in local[source.id] if isinstance(v, (ast.List, ast.Tuple))]
                if not bound:
                    continue
                values_module, values, values_before = module, bound[-1], func.lineno
            else:
                values_module, values, values_before = self.resolve(module, source, func.lineno)
            if not isinstance(values, (ast.List, ast.Tuple)) or id(values) in counted:
                continue
            counted.add(id(values))
            for case in values.elts:
                _, case_node, _ = self.resolve(values_module, case, values_before)
                argcount = len(case_node.elts) if isinstance(case_node, ast.Tuple) else 1
                if self.is_refusal_case(values_module, case, argcount, values_before):
                    total += 1
        return total

    def scan(self, module):
        hits = []
        for owner, func in _test_functions(module.tree):
            if (any(self.refusal_cases(module, dec) >= REFUSAL_GRID_MIN_CASES for dec in func.decorator_list)
                    or self.loop_refusal_cases(module, func) >= REFUSAL_GRID_MIN_CASES):
                parts = [str(module.path.relative_to(ROOT))] + owner + [func.name]
                hits.append("::".join(parts))
        return hits


def _call_name(func):
    if isinstance(func, ast.Attribute):
        return func.attr
    if isinstance(func, ast.Name):
        return func.id
    return None


def _argcount(node):
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        names = [n for n in (part.strip() for part in node.value.split(",")) if n]
        return len(names) or None
    if isinstance(node, (ast.List, ast.Tuple)) and all(
        isinstance(e, ast.Constant) and isinstance(e.value, str) for e in node.elts
    ):
        return len(node.elts) or None
    return None


def _test_functions(tree):
    for node in tree.body:
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and node.name.startswith("test"):
            yield [], node
        elif isinstance(node, ast.ClassDef) and node.name.startswith("Test"):
            for item in node.body:
                if isinstance(item, (ast.FunctionDef, ast.AsyncFunctionDef)) and item.name.startswith("test"):
                    yield [node.name], item


def _replaced_names(module):
    value = module.assignments[REPLACED_NAMES][-1][1]
    if not isinstance(value, (ast.Tuple, ast.List)):
        return None
    names = set()
    for elt in value.elts:
        if not (isinstance(elt, ast.Constant) and isinstance(elt.value, str) and elt.value.startswith("test")):
            return None
        names.add(elt.value)
    return names


def _rel(path):
    return path.relative_to(ROOT).as_posix()


def _is_go_test(name):
    return name.endswith("_test.go") and not name.startswith(("_", "."))


def _is_python_test(name):
    return name.endswith(".py") and (name.startswith("test_") or name.endswith("_test.py"))


def _skips_go_directory(path):
    return path.name in ("testdata", "vendor") or path.name.startswith((".", "_")) or os.path.exists(path / "go.mod")


def _walk(root, matches, skips, errors, blocked):
    top = ROOT / root
    if os.path.islink(top) or not os.path.isdir(top):
        errors.append(f"{root}: required scan root is missing or is not a real directory")
        blocked.append(root)
        return []

    def failed(exc):
        rel = _rel(pathlib.Path(exc.filename))
        errors.append(f"{rel}: unreadable directory ({exc})")
        blocked.append(rel)

    found = []
    for current, dirs, files in os.walk(top, onerror=failed):
        base = pathlib.Path(current)
        for name in list(dirs):
            path = base / name
            if os.path.islink(path):
                errors.append(f"{_rel(path)}: directory symlink inside a scan root")
                blocked.append(_rel(path))
                dirs.remove(name)
            elif skips(path):
                dirs.remove(name)
        found.extend(_rel(base / name) for name in files if matches(name))
    return sorted(found)


def _git_test_files():
    env = {k: v for k, v in os.environ.items() if k not in ("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE")}
    try:
        proc = subprocess.run(["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
                              cwd=ROOT, env=env, stdin=subprocess.DEVNULL, capture_output=True, timeout=GIT_TIMEOUT)
    except (OSError, subprocess.SubprocessError) as exc:
        raise BudgetError(f"cannot list the repository files with git: {exc}") from exc
    if proc.returncode != 0:
        raise BudgetError("cannot list the repository files with git: " + os.fsdecode(proc.stderr).strip())
    listed = {os.fsdecode(name) for name in proc.stdout.split(b"\0") if name}
    if "scripts/check_test_budget.py" not in listed:
        raise BudgetError("the git file list does not hold scripts/check_test_budget.py, so it is not complete")
    return {rel for rel in listed if _is_go_test(pathlib.PurePosixPath(rel).name)
            or _is_python_test(pathlib.PurePosixPath(rel).name)}


def _check_coverage(walked, errors, blocked):
    try:
        listed = _git_test_files()
    except BudgetError as exc:
        errors.append(str(exc))
        return
    for rel in sorted(listed - walked):
        if any(rel.startswith(prefix + "/") for prefix in blocked):
            continue
        if os.path.lexists(ROOT / rel):
            errors.append(f"{rel}: test file outside the budget scan; move it into a scanned directory")
        else:
            errors.append(f"{rel}: tracked test file missing from the working tree; restore it or stage its deletion")
    errors.extend(f"{rel}: git ignores this test file, so CI cannot see it" for rel in sorted(walked - listed))


def _read(rel, errors):
    try:
        return (ROOT / rel).read_bytes()
    except OSError as exc:
        errors.append(f"{rel}: unreadable test source ({exc})")
        return None


def _decode(rel, data, errors):
    try:
        return data.decode("utf-8").replace("\r\n", "\n").replace("\r", "\n")
    except UnicodeDecodeError as exc:
        errors.append(f"{rel}: unreadable test source ({exc})")
        return None


def _unique_object(pairs):
    data = dict(pairs)
    if len(data) != len(pairs):
        raise ValueError("an object repeats a key")
    return data


def _parse_json(data):
    try:
        return json.loads(data.decode("utf-8"), object_pairs_hook=_unique_object)
    except RecursionError as exc:
        raise ValueError("the data is nested too deeply") from exc


def _run_go_reader(files):
    go = shutil.which("go")
    if go is None:
        raise BudgetError("go is not on PATH; the test budget needs Go 1.26.2 or newer to read the Go tests")
    env = {k: v for k, v in os.environ.items()
           if k not in ("GOFLAGS", "GOOS", "GOARCH", "GO111MODULE", "GOEXPERIMENT")}
    env.update(GOENV="off", GOWORK="off", GOPROXY="off", CGO_ENABLED="0")
    request = json.dumps({"schema": GO_READER_SCHEMA, "files": files}).encode()
    try:
        proc = subprocess.Popen([go, *GO_READER], cwd=ROOT / GO_ROOT, env=env, stdin=subprocess.PIPE,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True)
    except OSError as exc:
        raise BudgetError(f"cannot start the Go test reader: {exc}") from exc
    try:
        out, err = proc.communicate(request, timeout=GO_READER_TIMEOUT)
    except BaseException as exc:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        proc.communicate()
        if isinstance(exc, subprocess.TimeoutExpired):
            raise BudgetError(f"the Go test reader did not finish in {GO_READER_TIMEOUT} s") from exc
        raise
    if proc.returncode != 0:
        detail = err.decode("utf-8", "replace").strip().replace("\n", "\n    ")
        raise BudgetError(f"the Go test reader failed with exit {proc.returncode}:\n    {detail}")
    return out


def _require(condition, message):
    if not condition:
        raise ValueError(message)


def _go_test_total(output, sources):
    data = _parse_json(output)
    _require(isinstance(data, dict) and set(data) == {"schema", "files"}, "unexpected top-level keys")
    _require(type(data["schema"]) is int and data["schema"] == GO_READER_SCHEMA, "unexpected schema")
    files = data["files"]
    _require(isinstance(files, list) and all(isinstance(f, dict) and set(f) == {"path", "sha256", "declarations"}
                                             for f in files), "unexpected file entry")
    _require([f["path"] for f in files] == list(sources), "the files are not the requested files")
    total = 0
    for file in files:
        path, source, last = file["path"], sources[file["path"]], -1
        _require(file["sha256"] == hashlib.sha256(source).hexdigest(), f"{path}: the content hash differs")
        _require(isinstance(file["declarations"], list), f"{path}: no declaration list")
        for item in file["declarations"]:
            _require(isinstance(item, dict) and set(item) == {"kind", "name", "line", "offset"}
                     and item["kind"] in GO_READER_KINDS and isinstance(item["name"], str) and item["name"]
                     and type(item["line"]) is int and type(item["offset"]) is int,
                     f"{path}: unexpected declaration")
            name, offset = item["name"].encode(), item["offset"]
            _require(offset > last and source[offset:offset + len(name)] == name,
                     f"{path}: {item['name']} is not at offset {offset}")
            last = offset
            total += item["kind"] == "test"
    return total


def _scan_go(files, hits, errors):
    if not os.path.isfile(ROOT / GO_ROOT / "go.mod"):
        errors.append(f"{GO_ROOT}/go.mod: Go module file missing")
        return 0
    sources = {}
    for rel in files:
        data = _read(rel, errors)
        if data is None:
            continue
        inner = rel[len(GO_ROOT) + 1:]
        sources[inner] = data
        text = _decode(rel, data, errors) if "/" not in inner else None
        for name, body in go_bodies(text or ""):
            if go_wording_only(body):
                hits[WORDING_RULE].append(f"{rel}::{name}")
    try:
        return _go_test_total(_run_go_reader(list(sources)), sources)
    except BudgetError as exc:
        errors.append(str(exc))
    except ValueError as exc:
        errors.append(f"the Go test reader returned an invalid result: {exc}")
    return 0


def _scan_python(files, hits, errors):
    modules = {}
    total = 0
    for rel in files:
        data = _read(rel, errors)
        text = None if data is None else _decode(rel, data, errors)
        if text is None:
            continue
        try:
            module = SourceModule(ROOT / rel, text)
        except (SyntaxError, ValueError, RecursionError, MemoryError) as exc:
            errors.append(f"{rel}: invalid test source ({exc})")
            continue
        counted = {id(func) for _, func in _test_functions(module.tree)}
        total += len(counted)
        for node in ast.walk(module.tree):
            if (isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and node.name.startswith("test")
                    and id(node) not in counted):
                errors.append(f"{rel}:{node.lineno}: {node.name} has a test name but is not a module function or a "
                              "direct method of a top-level Test class")
        if not module.path.name.startswith("test_"):
            continue
        modules[module.path] = module
        for name, body in py_bodies(text):
            if py_wording_only(body):
                hits[WORDING_RULE].append(f"{rel}::{name}")
    return modules, total


def scan():
    hits = {rule: [] for rule in RULES}
    errors = []
    blocked = []
    go_files = _walk(GO_ROOT, _is_go_test, _skips_go_directory, errors, blocked)
    python_files = [rel for root in PY_ROOTS
                    for rel in _walk(root, _is_python_test, lambda _path: False, errors, blocked)]
    _check_coverage(set(go_files) | set(python_files), errors, blocked)
    totals = {GO_LIMIT: _scan_go(go_files, hits, errors)}
    modules, totals[PY_LIMIT] = _scan_python(python_files, hits, errors)
    contract_paths = [ROOT / rel for rel in CONTRACT_MODULES]
    for path in contract_paths:
        if not os.path.isfile(path):
            errors.append(f"{path.relative_to(ROOT)}: strategy contract suite missing")
    if errors:
        raise BudgetError("test budget scan failed:\n" + "\n".join(f"  {e}" for e in errors))
    scanner = RefusalGridScanner(modules, load_composition())
    for path in sorted(modules):
        hits[REFUSAL_GRID_RULE].extend(scanner.scan(modules[path]))
    contract_names = {func.name for path in contract_paths for _, func in _test_functions(modules[path].tree)}
    for path in contract_paths:
        if REPLACED_NAMES not in modules[path].assignments:
            raise BudgetError(f"{path.relative_to(ROOT)}: {REPLACED_NAMES} missing; bind it to a tuple of "
                              "retired test names, empty when none")
        replaced = _replaced_names(modules[path])
        if replaced is None:
            raise BudgetError(f"{path.relative_to(ROOT)}: {REPLACED_NAMES} must be a tuple or list of test names")
        contract_names.update(replaced)
    for path in sorted(modules):
        if path in contract_paths:
            continue
        for owner, func in _test_functions(modules[path].tree):
            if func.name in contract_names:
                hits[CONTRACT_RULE].append("::".join([str(path.relative_to(ROOT))] + owner + [func.name]))
    return {rule: sorted(set(ids)) for rule, ids in hits.items()}, totals


def compare(hits, baseline):
    hit_set = set(hits)
    base_set = set(baseline)
    return sorted(hit_set - base_set), sorted(base_set - hit_set)


def load_baseline(path=BASELINE, missing_ok=False):
    name = BASELINE.relative_to(ROOT)
    try:
        if not stat.S_ISREG(os.lstat(path).st_mode):
            raise BudgetError(f"invalid baseline {name}: not a regular file")
        data = _parse_json(path.read_bytes())
    except FileNotFoundError as exc:
        if missing_ok:
            return None
        raise BudgetError(f"missing baseline {name}: restore it, or run {WRITE_COMMAND} and have a person review "
                          "the new file") from exc
    except (OSError, ValueError) as exc:
        raise BudgetError(f"invalid baseline {name}: {exc}") from exc
    if not isinstance(data, dict):
        raise BudgetError(f"invalid baseline {name}: expected an object with keys {', '.join(KEYS)}")
    unknown = sorted(set(data) - set(KEYS))
    missing = [key for key in KEYS if key not in data]
    if unknown or missing:
        raise BudgetError(f"invalid baseline {name}: unknown keys {unknown}, missing keys {missing}")
    out = {}
    for key in LIMITS:
        if type(data[key]) is not int or data[key] < 0:
            raise BudgetError(f"invalid baseline {name}: {key} must be a whole number, zero or higher")
        out[key] = data[key]
    for rule in RULES:
        entries = data[rule]
        if not isinstance(entries, list) or not all(isinstance(e, str) and e for e in entries):
            raise BudgetError(f"invalid baseline {name}: {rule} must list test identifiers")
        if len(set(entries)) != len(entries):
            raise BudgetError(f"invalid baseline {name}: {rule} repeats an identifier")
        out[rule] = entries
    return out


def write_baseline(data):
    name = BASELINE.relative_to(ROOT)
    temporary = None
    try:
        fd, temporary = tempfile.mkstemp(prefix=".test_budget_baseline.", suffix=".tmp", dir=BASELINE.parent)
        with os.fdopen(fd, "wb") as handle:
            handle.write((json.dumps(data, indent=2) + "\n").encode())
            handle.flush()
            os.fchmod(handle.fileno(), 0o644)
            os.fsync(handle.fileno())
        if load_baseline(pathlib.Path(temporary)) != data:
            raise BudgetError("the written data differs from the measured data")
        os.replace(temporary, BASELINE)
        temporary = None
    except (OSError, BudgetError) as exc:
        raise BudgetError(f"cannot write baseline {name}: {exc}") from exc
    finally:
        if temporary is not None:
            pathlib.Path(temporary).unlink(missing_ok=True)
    try:
        directory = os.open(BASELINE.parent, os.O_RDONLY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    except OSError as exc:
        raise BudgetError(f"baseline {name} is written, but its directory did not flush: {exc}") from exc


def report_limit(key, total, limit):
    label = LIMITS[key]
    if total > limit:
        print(f"test budget exceeded ({key}): {total} {label} test declarations, limit {limit}", file=sys.stderr)
        print(f"remove or merge a test, or run {WRITE_COMMAND} and have a person review the higher limit; "
              f"see {BUDGET_SECTION}", file=sys.stderr)
    elif total < limit:
        print(f"stale limit ({key}): {total} {label} test declarations, limit {limit}", file=sys.stderr)
        print(f"run {WRITE_COMMAND} to lower it", file=sys.stderr)
    return int(total != limit)


def report(rule, new, stale):
    rc = 0
    if rule == WORDING_RULE:
        if new:
            print("test budget exceeded: new tests assert only message wording", file=sys.stderr)
            for ident in new:
                print(f"  new: {ident}", file=sys.stderr)
            print("add an identifier to scripts/test_budget_baseline.json only when the wording drives an operator decision", file=sys.stderr)
            rc = 1
        if stale:
            print("baseline lists wording-only tests that no longer exist; run scripts/check_test_budget.py --write-baseline to tighten it", file=sys.stderr)
            for ident in stale:
                print(f"  stale: {ident}", file=sys.stderr)
            rc = 1
        return rc
    if rule == CONTRACT_RULE:
        if new:
            print(f"test budget exceeded ({rule}): new tests repeat a strategy contract test", file=sys.stderr)
            for ident in new:
                print(f"  new: {ident}", file=sys.stderr)
            print(f"add the strategy as a case of the contract suite ({', '.join(CONTRACT_MODULES)}) instead; see {CONTRACT_SECTION}", file=sys.stderr)
            rc = 1
        if stale:
            print(f"baseline lists contract-copy tests that no longer exist ({rule})", file=sys.stderr)
            for ident in stale:
                print(f"  stale: {ident}", file=sys.stderr)
            print("run scripts/check_test_budget.py --write-baseline to tighten it", file=sys.stderr)
            rc = 1
        return rc
    if new:
        print(f"test budget exceeded ({rule}): new tests repeat the no-edge refusal matrix", file=sys.stderr)
        for ident in new:
            print(f"  new: {ident}", file=sys.stderr)
        print(f"a no-edge strategy keeps one missing-mode refusal and reuses one admitted --mode=paper case; see {STRATEGY_SECTION}", file=sys.stderr)
        rc = 1
    if stale:
        print(f"baseline lists refusal-grid tests that no longer exist ({rule})", file=sys.stderr)
        for ident in stale:
            print(f"  stale: {ident}", file=sys.stderr)
        print(f"remove them from scripts/test_budget_baseline.json; see {STRATEGY_SECTION}", file=sys.stderr)
        rc = 1
    return rc


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--write-baseline", action="store_true")
    ap.add_argument("--list", action="store_true")
    args = ap.parse_args()
    try:
        baseline = load_baseline(missing_ok=args.write_baseline)
        hits, totals = scan()
        if args.list:
            for rule in RULES:
                for ident in hits[rule]:
                    print(f"{rule} {ident}")
        if args.write_baseline:
            added = {rule: compare(hits[rule], [] if baseline is None else baseline[rule])[0] for rule in RULES}
            if added[CONTRACT_RULE]:
                report(CONTRACT_RULE, added[CONTRACT_RULE], [])
                raise BudgetError(f"baseline not written: {CONTRACT_RULE} accepts no new identifier")
            write_baseline({**{key: totals[key] for key in LIMITS}, **{rule: hits[rule] for rule in RULES}})
            print(f"baseline written: {len(hits[WORDING_RULE])} wording-only tests, "
                  f"{len(hits[REFUSAL_GRID_RULE])} refusal-grid tests, "
                  f"{len(hits[CONTRACT_RULE])} contract-copy tests")
            for key in LIMITS:
                old = None if baseline is None else baseline[key]
                note = " RAISED, needs review" if old is None or totals[key] > old else ""
                print(f"{key}: {'none' if old is None else old} -> {totals[key]}{note}")
            for rule in RULES:
                for ident in added[rule]:
                    print(f"{rule}: added {ident}, needs review")
            return 0
    except BudgetError as exc:
        print(str(exc), file=sys.stderr)
        if args.write_baseline and str(exc).startswith("invalid baseline"):
            print("fix it, or delete it and review the new file", file=sys.stderr)
        return 1
    rc = 0
    for key, label in LIMITS.items():
        print(f"{label} test declarations: {totals[key]} (limit {baseline[key]})")
    labels = {WORDING_RULE: "wording-only tests", REFUSAL_GRID_RULE: "refusal-grid tests",
              CONTRACT_RULE: "contract-copy tests"}
    for rule in RULES:
        print(f"{labels[rule]}: {len(hits[rule])} (baseline {len(baseline[rule])})")
    for key in LIMITS:
        rc |= report_limit(key, totals[key], baseline[key])
    for rule in RULES:
        new, stale = compare(hits[rule], baseline[rule])
        rc |= report(rule, new, stale)
    return rc


if __name__ == "__main__":
    sys.exit(main())

#!/usr/bin/env python3
"""Fail a bug-fix merge request whose tests do not fail without the fix.

Of 322 bug fixes on develop from 2024-11 to 2026-11, 67 repaired an earlier
fix, and 35% of the bugs introduced in 2026 came from a fix. Most of those
fixes had a test, but not one that failed without the fix: the UTXO
mempool-limit fix shipped with no test and took three fixes; !3266 tested
with a 3-member vault, where simple and super majority are both 2, so the
test could not tell them apart and the bug became the !4481 double spend.
"Has a test" is not "has a test that fails without the fix", so this checks
the second.

The MR counts as a bug fix when its title looks like one (`fix:`,
`fix(scope):`, `[fix]`, `[hotfix]`, `[patch]`, `[bug]`, `[security]`, a title
whose first word is "Fix", or "hotfix"/"bugfix" anywhere), when one of its
commits is a conventional `fix:`/`fix(scope):`/`hotfix` commit, or when it has
the bug, security or caused-mainnet-issue label. A fix whose scope or subject
says it fixes lint, CI, docs, tests or a typo is not a bug fix, and neither is
a revert. Commits count only in the explicit forms, because "Fix lint" and
"fix review comments" commits are common in feature branches.

For a bug fix that changes Go code in the root module (other than test
support: *_test.go, testdata/, test/, mock/ and mocks/ directories), it:
  1. finds the tests the MR adds or changes: Test functions, gocheck suite
     methods and testify suite methods whose code differs from the merge
     base (comments and whitespace outside string literals do not count),
     plus tests in the same package that use a test helper, table or suite
     fixture the MR changed, and tests that read a fixture file (testdata/,
     test/fixtures/) the MR changed;
  2. runs them at the MR head with `go test -tags=mocknet`, and a test that
     does not run under mocknet (a mainnet-only file, a skip) again under the
     other tags CI tests its package with (scripts/test-quality-inventory.py);
  3. runs them again, with the same tags, in a copy of the head where every
     other file the MR changed is put back to its merge-base version (the
     MR's test files are kept), that is, without the fix. Test declarations
     that do not compile there are set aside so they do not stop the rest of
     the package's tests from running.
It passes when a test that passes at the head fails without the fix. It stops
at the first package that shows one, so a large MR costs little more than a
small one. A crash or a `go test -timeout` there counts as a failure; the
guard's own --budget running out does not.

A test that does not compile without the fix proves nothing at runtime. It is
accepted only when the compile errors name exported identifiers only: the fix
added exported API the test has to call, such as a new keeper method. When
they name an unexported identifier, the test calls a new internal helper, and
a helper's own unit test does not show the bug was on the path users take, so
the MR needs a test that drives the bug through code the base already has.

An added or changed regression suite (test/regression/suites/) also counts,
unverified: running a suite against the base needs Docker and a build of the
base, which is left for later. The job log says when a pass rests on one.

It fails on a bug fix that changes Go code but adds or changes no test or
regression suite, or whose tests all pass without the fix, until a human
reviewer adds the no-repro-test label: some fixes cannot be reproduced by a
test (mainnet-only state, multi-node timing).

In CI it reads the GitLab merge request variables. In the branch pipeline
scripts/gitlab-trigger-ci.sh starts for a fork MR (branch trigger-ci-mr-<iid>-*),
which has none, it reads the MR's title and labels from the GitLab API; the
labels count only while the MR's head is the commit under test. Locally it
defaults to the merge base of HEAD with origin/develop, and HEAD.
"""

import argparse
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path

_spec = importlib.util.spec_from_file_location(
    "test_integrity_guard", Path(__file__).with_name("test-integrity-guard.py")
)
guard = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(guard)
_spec = importlib.util.spec_from_file_location(
    "test_quality_inventory", Path(__file__).with_name("test-quality-inventory.py")
)
inventory = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(inventory)

LABEL = "no-repro-test"
FIX_LABELS = {"bug", "security", "caused-mainnet-issue"}
EX_TEMPFAIL = guard.EX_TEMPFAIL
GO_TEST_TIMEOUT = "10m"
MAX_LOG_LINES = 40
# Rounds of setting aside test declarations that do not compile without the fix.
MAX_ISOLATE_ROUNDS = 6
# The branch scripts/gitlab-trigger-ci.sh pushes to run CI for a fork MR.
TRIGGER_BRANCH = re.compile(r"^trigger-ci-mr-(\d+)-")

# --- Is this MR a bug fix? -------------------------------------------------

DRAFT = re.compile(r"^\s*(?:(?:draft|wip)\s*:|\[(?:draft|wip)\])\s*", re.I)
CONVENTIONAL = re.compile(r"^(?:hot|bug)?fix(?:\(([^)]*)\))?!?:\s*(.*)", re.I)
BRACKET = re.compile(r"\[(?:hot-?|bug-?)?fix\]|\[patch\]|\[bug\]|\[security\]", re.I)
HOTFIX = re.compile(r"\b(?:hot|bug)-?fix(?:es|ed)?\b", re.I)
# "Fix ...", "[gaia] Fix ...", "Bifrost: fix ..." (leading tags and one prefix).
FIX_WORD = re.compile(
    r"^(?:\[[^\]]*\]\s*)*(?:[\w/.-]+:\s*)?(fix(?:es|ed|ing)?)\b\s*(.*)", re.I
)
# Scopes and subjects of fixes that are not bug fixes.
NOT_BUG_SCOPES = {
    "ci", "lint", "test", "tests", "docs", "doc", "build", "typo", "fmt",
    "format", "regression", "simulation", "sim", "deps", "changelog",
}  # fmt: skip
NOT_BUG_SUBJECT = re.compile(
    r"^(?:the\s+|a\s+|some\s+)?(?:lint|linter|linting|typos?|flak[ey]\w*|ci|docs?|"
    r"comments?|review|format(?:ting)?|fmt|tests?|unit tests?|build|changelog|"
    r"merge conflicts?|conflicts?|rebase)\b",
    re.I,
)


def classify_subject(subject, title=True):
    """Why a title or commit subject marks a bug fix, or None.

    Commit subjects (title=False) count only in the explicit forms:
    conventional fix:/fix(scope):, [fix]-style tags and hotfix.
    """
    text = DRAFT.sub("", subject or "").strip()
    if not text or text.lower().startswith("revert"):
        return None
    m = CONVENTIONAL.match(text)
    if m:
        scope = (m[1] or "").strip().lower()
        if scope in NOT_BUG_SCOPES or NOT_BUG_SUBJECT.match(m[2]):
            return None
        return "conventional fix"
    m = BRACKET.search(text)
    if m:
        return f"{m[0]} tag"
    m = HOTFIX.search(text)
    if m:
        return f'"{m[0]}"'
    if title:
        m = FIX_WORD.match(text)
        if m and not NOT_BUG_SUBJECT.match(m[2]):
            return f'starts with "{m[1]}"'
    return None


def classify(title, subjects, labels):
    """(is a fix, reason) from the MR title, its commit subjects and labels."""
    reasons = []
    found = sorted(FIX_LABELS.intersection(label.lower() for label in labels))
    if found:
        reasons.append(f"label {', '.join(found)}")
    why = classify_subject(title)
    if why:
        reasons.append(f"title {title!r}: {why}")
    for subject in subjects:
        # A squash or one-commit MR repeats its title as the commit subject.
        if reasons and subject.strip() == title.strip():
            continue
        why = classify_subject(subject, title=False)
        if why:
            reasons.append(f"commit {subject!r}: {why}")
            break
    return bool(reasons), "; ".join(reasons)


# --- Which files are the fix, which are tests? -----------------------------

TEST_SUPPORT_DIRS = {"testdata", "mock", "mocks"}


def nested_modules(rev):
    """Directories (with a trailing slash) of Go modules other than the root one."""
    paths = guard.git("ls-tree", "-r", "--name-only", rev).stdout.splitlines()
    return tuple(p[: -len("go.mod")] for p in paths if p.endswith("/go.mod"))


def is_test_support(path):
    *dirs, _ = path.split("/")
    return (
        path.endswith("_test.go")
        or path.startswith("test/")
        or any(d in TEST_SUPPORT_DIRS for d in dirs)
    )


def is_go_production(path, nested):
    """A root-module Go file or go.mod/go.sum that is not test support."""
    if path.startswith(nested) or is_test_support(path):
        return False
    return path.endswith(".go") or path in ("go.mod", "go.sum")


def raw_changes(base, head):
    """(status, path) with renames split into a delete and an add."""
    fields = guard.git(
        "diff", "--no-ext-diff", "--no-renames", "--name-status", "-z", base, head
    ).stdout.split("\0")
    return [(fields[i][0], fields[i + 1]) for i in range(0, len(fields) - 1, 2)]


# --- Reading Go source -------------------------------------------------------

DECL_KEYWORDS = ("func", "type", "var", "const", "import")
FUNC_HEAD = re.compile(
    r"^func\s*(?:\(\s*(?:\w+\s+)?\*?\s*(\w+)(?:\[[^\]]*\])?\s*\)\s*)?(\w+)\s*"
    r"(?:\[[^\]]*\])?\s*\(([^()]*)\)"
)
GROUP_NAMES = re.compile(r"^\t(\w+)", re.M)
SINGLE_NAME = re.compile(r"^(?:type|var|const)\s+(\w+)")
GOCHECK_PARAM = re.compile(r"^\w+\s+\*\s*(?:check\.)?C$")
TESTING_T = re.compile(r"^\w+\s+\*\s*testing\.T$")
TESTIFY_RUN = re.compile(
    r"suite\.Run\(\s*\w+\s*,\s*(?:new\(\s*(\w+)\s*\)|&\s*(\w+)\s*\{)"
)
GOCHECK_FIXTURES = {"SetUpSuite", "SetUpTest", "TearDownTest", "TearDownSuite"}
# Methods gocheck or testify runs around a suite's tests without a call to them.
SUITE_HOOKS = GOCHECK_FIXTURES | {
    "SetupSuite", "SetupTest", "SetupSubTest", "TearDownSubTest", "BeforeTest",
    "AfterTest", "HandleStats",
}  # fmt: skip


def strip_comments(src):
    """src with comments blanked (newlines kept) and the top-level decl offsets."""
    out = []
    starts = []
    i, n, depth = 0, len(src), 0
    while i < n:
        c = src[i]
        if src.startswith("//", i):
            j = src.find("\n", i)
            j = n if j < 0 else j
            out.append(" " * (j - i))
            i = j
        elif src.startswith("/*", i):
            j = src.find("*/", i + 2)
            j = n if j < 0 else j + 2
            out.append("".join(ch if ch == "\n" else " " for ch in src[i:j]))
            i = j
        elif c in "\"'`":
            j = literal_end(src, i)
            out.append(src[i:j])
            i = j
        else:
            if c in "({[":
                depth += 1
            elif c in ")}]":
                depth = max(depth - 1, 0)
            elif depth == 0 and (i == 0 or src[i - 1] == "\n"):
                for kw in DECL_KEYWORDS:
                    end = i + len(kw)
                    if src.startswith(kw, i) and (end >= n or not src[end].isalnum()):
                        starts.append(i)
                        break
            out.append(c)
            i += 1
    return "".join(out), starts


def is_test_name(name):
    """A name go test runs as a top-level test: Test, then not a lowercase letter."""
    return name.startswith("Test") and (len(name) == 4 or not name[4].islower())


def literal_end(code, i):
    """The index just past the Go string, raw string or rune literal at code[i]."""
    quote, j, n = code[i], i + 1, len(code)
    while j < n and code[j] != quote:
        if quote != "`" and code[j] == "\\":
            j += 1
        elif quote != "`" and code[j] == "\n":
            break
        j += 1
    return j + 1


def normalize(code):
    """code with each whitespace run outside literals as one space; literals kept."""
    out, i, n, space = [], 0, len(code), False
    while i < n:
        c = code[i]
        if c.isspace():
            space, i = True, i + 1
            continue
        if space and out:
            out.append(" ")
        space = False
        j = literal_end(code, i) if c in "\"'`" else i + 1
        out.append(code[i:j])
        i = j
    return "".join(out)


STRING_LITERAL = re.compile(r'"((?:[^"\\\n]|\\.)*)"|`([^`]*)`')


def string_literals(code):
    return [m[1] if m[1] is not None else m[2] for m in STRING_LITERAL.finditer(code)]


class Decl:
    """A top-level declaration: names it declares and its code without comments.

    start and end are its offsets in the source, without trailing blank space.
    """

    def __init__(self, code, start=0):
        self.code = code.strip()
        self.start = start + (len(code) - len(code.lstrip()))
        self.end = start + len(code.rstrip())
        self.norm = normalize(self.code)
        self.recv = self.name = self.kind = None
        self.names = []
        m = FUNC_HEAD.match(self.code)
        if m:
            self.recv, self.name, params = m[1], m[2], " ".join(m[3].split())
            self.names = [self.name]
            # gocheck and testify run every method whose name starts with Test.
            if self.name.startswith("Test") and self.name != "TestMain":
                if (
                    not self.recv
                    and is_test_name(self.name)
                    and TESTING_T.match(params)
                ):
                    self.kind = "plain"
                elif self.recv and GOCHECK_PARAM.match(params):
                    self.kind = "gocheck"
                elif self.recv and not params:
                    self.kind = "testify"
        elif not self.code.startswith("import"):
            group = re.match(r"^(?:type|var|const)\s*\(", self.code)
            if group:
                self.names = GROUP_NAMES.findall(self.code)
            else:
                single = SINGLE_NAME.match(self.code)
                self.names = [single[1]] if single else []

    @property
    def key(self):
        return (self.recv, self.name) if self.name else ("", self.norm[:80])


def parse_go(src):
    code, starts = strip_comments(src)
    bounds = starts + [len(code)]
    return [Decl(code[a:b], a) for a, b in zip(bounds, bounds[1:])]


class Test:
    def __init__(self, pkg, kind, name, recv=None, why="changed"):
        self.pkg, self.kind, self.name, self.recv, self.why = pkg, kind, name, recv, why
        self.head = self.base = None
        self.tags = "mocknet"

    @property
    def label(self):
        return f"{self.recv}.{self.name}" if self.recv else self.name

    def __eq__(self, other):
        return (self.pkg, self.recv, self.name) == (other.pkg, other.recv, other.name)

    def __hash__(self):
        return hash((self.pkg, self.recv, self.name))


def show(rev, path):
    result = guard.git("show", f"{rev}:{path}", check=False)
    return result.stdout if result.returncode == 0 else ""


def package_tests(tree, pkg):
    """Every test decl in the package's *_test.go files in tree, and its hooks."""
    decls = []
    for path in sorted((Path(tree) / pkg).glob("*_test.go")):
        decls.extend(parse_go(path.read_text(errors="replace")))
    hooks = {"gocheck": [], "testify": {}}
    for d in decls:
        if d.kind != "plain":
            continue
        if "TestingT(" in d.code:
            hooks["gocheck"].append(d.name)
        for m in TESTIFY_RUN.finditer(d.code):
            hooks["testify"][m[1] or m[2]] = d.name
    return decls, hooks


def references_fixture(decl, fixture, pkg):
    """Whether decl names the fixture file, its name or a directory holding it."""
    name = os.path.basename(fixture)
    here = os.path.normpath(pkg)
    for lit in string_literals(decl.code):
        if "/" not in lit and lit == name:
            return True
        if len(lit) < 3:
            continue
        path = os.path.normpath(os.path.join(pkg, lit))
        if path != here and (path == fixture or fixture.startswith(path + "/")):
            return True
    return False


def fixture_packages(tree, fixture, nested):
    """(packages with tests that may read fixture, the package owning its testdata)."""
    owner = None
    parts = fixture.split("/")
    if "testdata" in parts[:-1]:
        owner = "/".join(parts[: parts.index("testdata")]) or "."
    result = guard.git(
        "-C", tree, "grep", "-l", "-F", "-e", os.path.basename(fixture), "--",
        "*_test.go", check=False,
    )  # fmt: skip
    pkgs = {
        os.path.dirname(path) or "."
        for path in result.stdout.splitlines()
        if guard.is_test_file(path) and not path.startswith(nested)
    }
    if owner:
        pkgs.add(owner)
    return sorted(pkgs), owner


def new_entry():
    return {"tests": [], "helpers": {}, "suites": {}, "all": None}


def changed_tests(base, head, test_files, tree, fixtures=(), nested=()):
    """Tests the MR adds or changes, by package, and the helpers it changed.

    fixtures are changed non-Go test support files, such as testdata/ files.
    """
    by_pkg = {}
    parsed = {}

    def tests_of(pkg):
        # Several fixtures can lead to one package: parse it once.
        if pkg not in parsed:
            parsed[pkg] = package_tests(tree, pkg)
        return parsed[pkg]

    for old, new in test_files:
        pkg = os.path.dirname(new) or "."
        before = {d.key: d.norm for d in parse_go(show(base, old))} if old else {}
        entry = by_pkg.setdefault(pkg, new_entry())
        for d in parse_go(show(head, new)):
            if before.get(d.key) == d.norm:
                continue
            if d.kind:
                entry["tests"].append(Test(pkg, d.kind, d.name, d.recv))
            elif d.recv and d.name in GOCHECK_FIXTURES:
                entry["suites"][d.recv] = f"its suite's {d.recv} fixture changed"
            else:
                # init and TestMain run for every test; that is not a helper.
                for n in d.names:
                    if n not in ("_", "init", "TestMain"):
                        entry["helpers"][n] = f"uses changed helper {n}"
    for fixture in fixtures:
        pkgs, owner = fixture_packages(tree, fixture, nested)
        for pkg in pkgs:
            decls, _ = tests_of(pkg)
            entry = by_pkg.setdefault(pkg, new_entry())
            why = f"uses changed fixture {fixture}"
            found = False
            for d in decls:
                if not references_fixture(d, fixture, pkg):
                    continue
                found = True
                if d.kind:
                    test = Test(pkg, d.kind, d.name, d.recv, why)
                    if test not in entry["tests"]:
                        entry["tests"].append(test)
                elif d.recv and d.name in GOCHECK_FIXTURES:
                    entry["suites"].setdefault(d.recv, f"its suite's {d.recv} {why}")
                elif d.name in ("init", "TestMain"):
                    entry["all"] = entry["all"] or f"{d.name} {why}"
                else:
                    for n in d.names:
                        entry["helpers"].setdefault(n, f"uses {n}, which {why}")
            if pkg == owner and not found:
                # Read in a way this cannot follow (embed, a computed path):
                # every test of the package that owns the testdata.
                entry["all"] = (
                    entry["all"] or f"its package's testdata {fixture} changed"
                )
    result = {}
    for pkg, entry in by_pkg.items():
        decls, hooks = tests_of(pkg)
        tests = list(dict.fromkeys(entry["tests"]))
        helpers = entry["helpers"]
        pattern = (
            re.compile(r"\b(" + "|".join(map(re.escape, sorted(helpers))) + r")\b")
            if helpers
            else None
        )
        if pattern:
            # A helper a suite fixture, init or TestMain calls affects their tests.
            for d in decls:
                if d.kind:
                    continue
                m = pattern.search(d.norm.partition("{")[2])
                if not m:
                    continue
                if d.recv and d.name in GOCHECK_FIXTURES:
                    entry["suites"].setdefault(
                        d.recv, f"its suite's {d.recv} fixture {helpers[m[1]]}"
                    )
                elif d.name in ("init", "TestMain"):
                    entry["all"] = entry["all"] or f"{d.name} {helpers[m[1]]}"
        for d in decls:
            if not d.kind:
                continue
            test = Test(pkg, d.kind, d.name, d.recv)
            if test in tests:
                continue
            if entry["all"]:
                test.why = entry["all"]
            elif d.recv in entry["suites"]:
                test.why = entry["suites"][d.recv]
            elif pattern:
                # The body only: the header names the test itself.
                body = d.norm.partition("{")[2]
                m = pattern.search(body)
                if not m:
                    continue
                test.why = helpers[m[1]]
            else:
                continue
            tests.append(test)
        if tests:
            result[pkg] = (tests, hooks)
    return result


# --- Running go test ---------------------------------------------------------

PLAIN_RESULT = re.compile(r"^\s*--- (PASS|FAIL|SKIP): (\S+)", re.M)
CHECK_RESULT = re.compile(
    r"^(PASS|FAIL EXPECTED|FAIL|PANIC|MISS|SKIP):\s+\S+:\d+:\s+(\w+)\.(\w+)", re.M
)
BUILD_FAILED = re.compile(r"^FAIL\s+\S+\s+\[(?:build|setup) failed\]", re.M)
COMPILE_ERROR = re.compile(r"^(\S+\.go):(\d+)(?::\d+)?: (.+)$", re.M)
STATUS = {
    "PASS": "PASS",
    "FAIL EXPECTED": "PASS",
    "FAIL": "FAIL",
    "PANIC": "FAIL",
    "MISS": "FAIL",
    "SKIP": "SKIP",
}
INFRA = re.compile(
    r"^go: .*(?:dial tcp|i/o timeout|TLS handshake timeout|connection refused|"
    r"connection reset|unexpected EOF|no such host|Service Unavailable|Bad Gateway|"
    r"Gateway Timeout|could not read Username|terminal prompts disabled)",
    re.M,
)
# The identifier each kind of compile error names.
MISSING = (
    re.compile(r"undefined: (?:\w+\.)?(\w+)"),
    re.compile(r"has no field or method (\w+)"),
    re.compile(r"unknown field (\w+) in struct literal"),
    re.compile(r"arguments in call to (?:\S+\.)?(\w+)"),
    re.compile(r"in (?:argument|call) to (?:\S+\.)?(\w+)"),
    re.compile(r"(?:\S+\.)?(\w+)(?:\([^)]*\))? returns \d+ values?"),
)


OUT_OF_TIME = "OUT OF TIME"


class InfraError(Exception):
    pass


def compile_errors(output):
    """[(file, line, message)] of the compile errors in go test output."""
    return [(m[1], int(m[2]), m[3]) for m in COMPILE_ERROR.finditer(output)]


def missing_identifiers(errors):
    """The identifiers errors ((file, message) or (file, line, message)) name."""
    names = []
    for *_, message in errors:
        for pattern in MISSING:
            m = pattern.search(message)
            if m:
                names.append(m[1])
                break
    return list(dict.fromkeys(names))


def tag_configs(pkg):
    """Build tags to try for pkg: mocknet, then the others CI tests pkg with."""
    tags = ["mocknet"]
    for module, tag, patterns, *_ in inventory.SELECTIONS:
        if module != "." or tag in tags:
            continue
        for pattern in patterns:
            pattern = pattern.removeprefix("./")
            if pattern == "...":
                hit = True
            elif pattern.endswith("/..."):
                root = pattern[: -len("/...")]
                hit = pkg == root or pkg.startswith(root + "/")
            else:
                hit = pkg == pattern
            if hit:
                tags.append(tag)
                break
    return tags


def go_test(tree, pkg, args, timeout, tags="mocknet"):
    """(exit code, output) of go test; the code is None when the guard's time ran out."""
    cmd = [
        "go",
        "test",
        f"-tags={tags}",
        "-vet=off",
        f"-timeout={GO_TEST_TIMEOUT}",
        "-v",
    ]
    cmd += [f"./{pkg}" if pkg != "." else ".", *args]
    print(f"  $ {' '.join(cmd)}", flush=True)
    try:
        result = subprocess.run(
            cmd, cwd=tree, capture_output=True, encoding="utf-8", errors="replace",
            timeout=timeout,
        )  # fmt: skip
    except subprocess.TimeoutExpired as exc:
        out = exc.stdout or ""
        out = out.decode(errors="replace") if isinstance(out, bytes) else out
        return None, out + "\n(go test killed: ran past the guard's time limit)\n"
    output = result.stdout + result.stderr
    if INFRA.search(output):
        raise InfraError(INFRA.search(output)[0])
    return result.returncode, output


def run_package(tree, pkg, tests, hooks, timeout, tags="mocknet"):
    """({test: status}, whether the build failed, the go test output) for pkg in tree."""
    runs = []
    plain = [t for t in tests if t.kind == "plain"]
    if plain:
        names = "|".join(t.name for t in plain)
        runs.append((plain, ["-run", f"^({names})$"]))
    gocheck = [t for t in tests if t.kind == "gocheck"]
    if gocheck and hooks["gocheck"]:
        names = "|".join(f"{t.recv}\\.{t.name}" for t in gocheck)
        hook = "|".join(hooks["gocheck"])
        runs.append(
            (gocheck, ["-run", f"^({hook})$", "-check.v", "-check.f", f"^({names})$"])
        )
    testify = {}
    for t in tests:
        if t.kind == "testify" and t.recv in hooks["testify"]:
            testify.setdefault(hooks["testify"][t.recv], []).append(t)
    for hook, group in testify.items():
        names = "|".join(t.name for t in group)
        runs.append((group, ["-run", f"^{hook}$/^({names})$"]))

    results = {}
    build_failed, outputs = False, []
    deadline = time.monotonic() + timeout
    for group, args in runs:
        left = deadline - time.monotonic()
        if left <= 0:
            for t in group:
                results[t] = OUT_OF_TIME
            continue
        code, output = go_test(tree, pkg, args, left, tags)
        outputs.append(output)
        if BUILD_FAILED.search(output):
            build_failed = True
            for t in group:
                results[t] = "BUILD FAIL"
            continue
        seen = {}
        for m in PLAIN_RESULT.finditer(output):
            seen[m[2]] = m[1]
        for m in CHECK_RESULT.finditer(output):
            seen[f"{m[2]}.{m[3]}"] = STATUS[m[1]]
        for t in group:
            key = t.label if t.kind == "gocheck" else t.name
            if t.kind == "testify":
                key = f"{hooks['testify'][t.recv]}/{t.name}"
            status = seen.get(key)
            if status is None and code is None:
                # The guard killed go test: no result, and not a test failure.
                status = OUT_OF_TIME
            elif status is None:
                # A crash or a go test -timeout ends the binary without a result.
                status = "FAIL" if code else "NOT RUN"
            results[t] = status
    for t in tests:
        # A suite method with no gocheck or testify hook to run it.
        results.setdefault(t, "NOT RUN")
    return results, build_failed, "\n".join(outputs)


def failure_excerpt(output, test):
    """The start of test's failure: from its === RUN line, or gocheck's FAIL: line."""
    lines = output.splitlines()
    if test.kind == "gocheck":
        start = re.compile(rf"^(?:FAIL|PANIC|MISS):\s+\S+:\d+:\s+{test.label}\b")
    else:
        start = re.compile(rf"^\s*=== RUN\s+(?:\w+/)?{test.name}$")
    first = next((i for i, line in enumerate(lines) if start.match(line)), None)
    if first is None:
        first = next(
            (i for i, line in enumerate(lines)
             if re.match(r"^\s*(--- FAIL|FAIL:|PANIC:|panic:)", line)),
            max(len(lines) - MAX_LOG_LINES, 0),
        )  # fmt: skip
    excerpt = lines[first:][:MAX_LOG_LINES]
    if test.kind != "gocheck":
        # Stop at the test's own result line rather than run into the next test.
        end = re.compile(rf"^\s*--- FAIL: (?:\w+/)?{test.name}\b")
        last = next((i for i, line in enumerate(excerpt) if end.match(line)), None)
        if last is not None:
            excerpt = excerpt[: last + 1]
    return excerpt


UNUSED_IMPORT = re.compile(r'^"[^"]+" imported (?:as \w+ )?and not used')


def blank(src, start, end):
    """src with src[start:end] replaced by spaces, newlines kept."""
    return src[:start] + re.sub(r"[^\n]", " ", src[start:end]) + src[end:]


def set_aside(tree, pkg, errors, originals=None):
    """Blank the test declarations (and unused imports) that errors point at.

    Returns the (recv, name) keys and the names of the declarations blanked.
    originals, when given, gets each file's content before its first change.
    """
    by_file = {}
    keys, names = set(), set()
    pkg_dir = Path(tree, pkg).resolve()
    # A symlinked package directory can lead out of the tree too.
    if not pkg_dir.is_relative_to(Path(tree).resolve()):
        return keys, names
    for path, line, message in errors:
        by_file.setdefault(path, []).append((line, message))
    for path, items in by_file.items():
        file = Path(tree, path)
        if not file.is_file():
            file = Path(tree, pkg, os.path.basename(path))
        # The MR controls these paths (a //line directive can name any file):
        # write only a test file of the package under comparison, in this tree.
        if (
            not file.is_file()
            or not file.name.endswith("_test.go")
            or file.resolve().parent != pkg_dir
        ):
            continue
        src = file.read_text(errors="replace")
        lines = src.split("\n")
        decls = parse_go(src)
        out = src
        for line, message in items:
            if UNUSED_IMPORT.match(message) and 0 < line <= len(lines):
                start = sum(len(x) + 1 for x in lines[: line - 1])
                out = blank(out, start, start + len(lines[line - 1]))
                continue
            if not 0 < line <= len(lines):
                continue
            first = sum(len(x) + 1 for x in lines[: line - 1])
            last = first + len(lines[line - 1])
            for d in decls:
                if d.start <= last and first < d.end:
                    if d.code.startswith("import"):
                        break
                    out = blank(out, d.start, d.end)
                    keys.add((d.recv, d.name))
                    names.update(d.names)
                    break
        if out != src:
            if originals is not None:
                originals.setdefault(file, src)
            file.write_text(out)
    return keys, names


def run_head(tree, pkg, tests, hooks, deadline):
    """Run tests at the MR head, under mocknet and then the package's other tags.

    Sets t.head and t.tags. Returns the output of a failed build, else None.
    """
    pending = list(tests)
    configs = tag_configs(pkg)
    for i, tags in enumerate(configs):
        left = deadline - time.monotonic()
        if left <= 0:
            break
        if i:
            print(
                f"  {len(pending)} test(s) did not run with -tags={configs[i - 1]}; "
                f"trying -tags={tags}"
            )
        results, failed, output = run_package(tree, pkg, pending, hooks, left, tags)
        if failed and not i:
            for t, status in results.items():
                t.head, t.tags = status, tags
            return output
        if failed:
            print(f"  They do not build with -tags={tags}.")
            break
        for t, status in results.items():
            if t.head is None or status != "NOT RUN":
                t.head, t.tags = status, tags
        pending = [t for t in pending if t.head in ("NOT RUN", "SKIP")]
        if not pending:
            break
    return None


def run_without(tree, pkg, tests, hooks, deadline):
    """Run tests (each under its t.tags) in the tree without the fix; set t.base.

    When the package's tests do not compile there, the test declarations the
    errors point at are set aside and the rest run again, so a test of a helper
    the fix adds does not stop a test of the old code from running. Returns
    (the compile errors, the names set aside, the go test output).
    """
    errors, set_aside_names, outputs = [], set(), []
    by_tags = {}
    for t in tests:
        by_tags.setdefault(t.tags, []).append(t)
    for tags, todo in by_tags.items():
        out_of_time = False
        # What one tag group sets aside need not fail to build under the next.
        originals = {}
        try:
            for _ in range(MAX_ISOLATE_ROUNDS):
                left = deadline - time.monotonic()
                if left <= 0:
                    out_of_time = True
                    break
                results, failed, output = run_package(
                    tree, pkg, todo, hooks, left, tags
                )
                outputs.append(output)
                if not failed:
                    for t, status in results.items():
                        t.base = status
                    break
                found = compile_errors(output)
                in_tests = [e for e in found if e[0].endswith("_test.go")]
                errors.extend((p, message) for p, _, message in in_tests or found)
                keys, names = set_aside(tree, pkg, in_tests, originals)
                set_aside_names |= names
                # Without its init, TestMain or suite setup, a test can fail for
                # that alone: it cannot show the fix either.
                whole = any(not r and n in ("init", "TestMain") for r, n in keys)
                suites = {r for r, n in keys if r and n in SUITE_HOOKS}
                for t in todo:
                    if (
                        not keys
                        or whole
                        or (t.recv, t.name) in keys
                        or t.recv in suites
                    ):
                        t.base = "BUILD FAIL"
                todo = [t for t in todo if t.base is None]
                if not keys or not todo:
                    break
        finally:
            for file, src in originals.items():
                file.write_text(src)
        for t in todo:
            if t.base is None:
                t.base = OUT_OF_TIME if out_of_time else "BUILD FAIL"
    return list(dict.fromkeys(errors)), set_aside_names, "\n".join(outputs)


# --- Trees -------------------------------------------------------------------


def add_worktree(rev, root):
    path = tempfile.mkdtemp(prefix="fix-repro-", dir=root)
    guard.git("worktree", "add", "--quiet", "--detach", path, rev)
    return path


def remove_worktree(path):
    guard.git("worktree", "remove", "--force", path, check=False)
    shutil.rmtree(path, ignore_errors=True)
    guard.git("worktree", "prune", check=False)


def revert_fix(tree, base, changes):
    """Put every changed production file in tree back to its base version."""
    restore = [p for s, p in changes if s != "A"]
    for status, path in changes:
        if status == "A":
            Path(tree, path).unlink(missing_ok=True)
    if restore:
        subprocess.run(
            ["git", "checkout", base, "--pathspec-from-file=-", "--pathspec-file-nul"],
            cwd=tree, input="\0".join(restore), check=True, capture_output=True,
            text=True,
        )  # fmt: skip


def head_tree(head):
    """The current checkout when it is the clean MR head, else None."""
    if guard.git("rev-parse", "HEAD").stdout.strip() != head:
        return None
    if guard.git("status", "--porcelain", "--untracked-files=no").stdout.strip():
        return None
    return os.getcwd()


# --- The check ---------------------------------------------------------------


def commit_subjects(base, head):
    if guard.shallow():
        try:
            guard.fetch("--depth=200", "origin", head)
        except guard.FetchError:
            pass
    result = guard.git(
        "log", "--no-merges", "--format=%s", f"{base}..{head}", check=False
    )
    return result.stdout.splitlines() if result.returncode == 0 else []


def print_table(tests):
    pw = max(len("package"), *(len(t.pkg) for t in tests))
    tw = max(len("test"), *(len(t.label) for t in tests))
    print(
        f"  {'package':<{pw}}  {'test':<{tw}}  {'HEAD':<10}  {'without fix':<11}  why"
    )
    for t in tests:
        print(
            f"  {t.pkg:<{pw}}  {t.label:<{tw}}  {t.head or '-':<10}  "
            f"{t.base or '-':<11}  {t.why}"
        )


HOW_TO_FIX = """How to fix:
  - Add or change a test that fails on the code before this MR and passes with
    it, and check it fails without the fix before pushing:
      python3 scripts/fix-repro-guard.py --title "fix: ..."
    (locally it compares HEAD with its merge base with origin/develop).
  - Reproduce the bug through code the base already has (a handler, manager,
    keeper or chain-client method) with the inputs that broke it, not only
    through a helper the fix adds: a helper's own test does not show the bug
    is gone from the path users take.
  - Pick inputs that tell the right behavior from the wrong one, e.g. a vault
    large enough that simple and super majority differ (!3266 -> !4481).
  - A regression suite under test/regression/suites/ counts too.
  - If no test can reproduce the bug (mainnet-only state, multi-node timing),
    say why in the MR description; a human reviewer then adds the
    {label} label and runs a new pipeline (labels are read when the pipeline
    is created). Bots and agents never add it."""


def trigger_mr(env):
    """The MR a scripts/gitlab-trigger-ci.sh branch pipeline runs for, or None.

    That pipeline has no merge request variables, so its title and labels come
    from the GitLab API (the project is public).
    """
    if env.get("CI_MERGE_REQUEST_IID"):
        return None
    m = TRIGGER_BRANCH.match(env.get("CI_COMMIT_REF_NAME", ""))
    if not m:
        return None
    api = env.get("CI_API_V4_URL", "https://gitlab.com/api/v4")
    project = env.get("CI_PROJECT_ID", "thorchain%2Fthornode")
    url = f"{api}/projects/{project}/merge_requests/{m[1]}"
    with urllib.request.urlopen(url, timeout=60) as response:
        return json.load(response)


def main():
    env = os.environ
    parser = argparse.ArgumentParser(description=__doc__.split("\n", 1)[0])
    parser.add_argument("--base", help="diff base (default: the MR's diff base SHA)")
    parser.add_argument("--head", help="MR head (default: the MR's source branch SHA)")
    parser.add_argument(
        "--title",
        default=env.get("CI_MERGE_REQUEST_TITLE", ""),
        help="MR title (default: CI_MERGE_REQUEST_TITLE)",
    )
    parser.add_argument(
        "--labels",
        default=env.get("CI_MERGE_REQUEST_LABELS", ""),
        help="comma-separated MR labels (default: CI_MERGE_REQUEST_LABELS)",
    )
    parser.add_argument(
        "--budget",
        type=float,
        default=30,
        help="minutes to spend on go test before giving up (default: 30)",
    )
    args = parser.parse_args()
    target = env.get("CI_MERGE_REQUEST_TARGET_BRANCH_NAME") or "develop"
    try:
        mr = trigger_mr(env)
    except (OSError, ValueError) as exc:
        print(f"fix-repro-guard: could not read the MR this branch runs for: {exc}")
        return EX_TEMPFAIL
    if mr:
        print(
            f"Branch pipeline for !{mr['iid']}: reading its title and labels from the API"
        )
        args.title = args.title or mr.get("title", "")
        target = mr.get("target_branch") or target
        if mr.get("sha") == env.get("CI_COMMIT_SHA"):
            args.labels = args.labels or ",".join(mr.get("labels", []))
        else:
            print(
                f"  Its head {str(mr.get('sha'))[:12]} is not the commit under test, "
                "so its labels do not apply."
            )
    labels = [label.strip() for label in args.labels.split(",") if label.strip()]

    head = (
        args.head
        or env.get("CI_MERGE_REQUEST_SOURCE_BRANCH_SHA")
        or env.get("CI_COMMIT_SHA")
        or "HEAD"
    )
    try:
        guard.ensure_commit(head)
        head = guard.git("rev-parse", f"{head}^{{commit}}").stdout.strip()
        base = args.base or env.get("CI_MERGE_REQUEST_DIFF_BASE_SHA")
        if base:
            guard.ensure_commit(base)
            base = guard.git("rev-parse", f"{base}^{{commit}}").stdout.strip()
        else:
            base = guard.merge_base(head, target)
            print(f"No MR diff base given; using the merge base with origin/{target}")
    except guard.FetchError as exc:
        print(f"fix-repro-guard: {exc}")
        return EX_TEMPFAIL

    print(f"Checking the MR's own diff {base[:12]}..{head[:12]}")
    is_fix, why = classify(args.title, commit_subjects(base, head), labels)
    if not is_fix:
        print("Not a bug fix by its title, commits or labels; nothing to check.")
        return 0
    print(f"Bug fix: {why}")

    nested = nested_modules(head)
    changes = raw_changes(base, head)
    fix = [(s, p) for s, p in changes if is_go_production(p, nested)]
    if not fix:
        print(
            "It changes no Go code outside tests in the root module; nothing to reproduce."
        )
        return 0
    revert = [(s, p) for s, p in changes if not is_test_support(p)]
    print(f"\nThe fix: {len(fix)} Go files (and {len(revert) - len(fix)} other files)")
    print("put back to the base for the run without the fix:")
    for status, path in revert[:30]:
        print(f"  {status} {path}")
    if len(revert) > 30:
        print(f"  ... and {len(revert) - 30} more")

    test_files = []
    for status, old, new in guard.changed_files(base, head):
        path = new or old
        if status == "D" or not guard.is_test_file(path) or path.startswith(nested):
            continue
        test_files.append((None if status == "A" else old, path))
    suites = [
        new or old
        for status, old, new in guard.changed_files(base, head)
        if status != "D" and guard.is_suite(new or old)
    ]
    # Fixture files the tests read (testdata/, test/fixtures/); the regression
    # suites and their goldens are handled above.
    fixtures = [
        path
        for _, path in changes
        if is_test_support(path)
        and not path.endswith(".go")
        and not path.startswith(nested)
        and not path.startswith("test/regression/")
    ]

    exit_code = run_check(
        base, head, revert, test_files, suites, args.budget, fixtures, nested
    )
    if exit_code != 1:
        return exit_code
    if LABEL in labels:
        print(
            f"\nThe MR has the {LABEL} label; a reviewer accepted the fix without a repro test."
        )
        return 0
    print("\n" + HOW_TO_FIX.format(label=LABEL))
    return 1


def run_check(base, head, revert, test_files, suites, budget, fixtures=(), nested=()):
    tmp_root = tempfile.mkdtemp(prefix="fix-repro-guard-")
    trees = []
    try:
        tree = head_tree(head)
        if tree is None:
            tree = add_worktree(head, tmp_root)
            trees.append(tree)
        by_pkg = changed_tests(base, head, test_files, tree, fixtures, nested)
        tests = [t for pkg_tests, _ in by_pkg.values() for t in pkg_tests]
        print(f"\nTests the MR adds or changes: {len(tests)} in {len(by_pkg)} packages")
        for t in tests:
            print(f"  {t.pkg}  {t.label}  ({t.why})")
        if suites:
            print("Regression suites the MR adds or changes:")
            for suite in suites:
                print(f"  {suite}")
        if not tests and not suites:
            print(
                "\nFAIL: this bug fix adds or changes no Go test, test fixture or "
                "regression suite."
            )
            return 1
        if not tests:
            print(
                "\nPASS (unverified): the repro is in regression suites, which this job "
                "does not yet run without the fix. Reviewers: check a suite fails without it."
            )
            return 0

        without = add_worktree(head, tmp_root)
        trees.append(without)
        revert_fix(without, base, revert)

        fix_dirs = {os.path.dirname(p) or "." for _, p in revert}
        order = sorted(by_pkg, key=lambda p: (p not in fix_dirs, p))
        deadline = time.monotonic() + budget * 60
        runtime, compile_only, inconclusive = [], [], []
        for pkg in order:
            pkg_tests, hooks = by_pkg[pkg]
            if runtime:
                for t in pkg_tests:
                    t.head = t.base = "skipped"
                continue
            left = deadline - time.monotonic()
            if left <= 0:
                print(f"\n== {pkg}: not run, the {budget:g} minute budget is spent")
                continue
            print(f"\n== {pkg}: with the fix (MR head)", flush=True)
            output = run_head(tree, pkg, pkg_tests, hooks, deadline)
            if output is not None:
                print("  The tests do not build at the MR head:")
                print(
                    "\n".join(
                        "    " + line for line in output.splitlines()[-MAX_LOG_LINES:]
                    )
                )
                continue
            passing = [t for t in pkg_tests if t.head == "PASS"]
            for t in pkg_tests:
                if t.head == OUT_OF_TIME:
                    print(f"  {t.label}: the {budget:g} minute budget ran out first")
                elif t.head not in ("PASS", None):
                    print(
                        f"  {t.label}: {t.head} at the MR head, so it cannot show the fix"
                    )
            if not passing:
                continue
            if deadline - time.monotonic() <= 0:
                print(
                    f"  Not run without the fix: the {budget:g} minute budget is spent"
                )
                continue
            print(f"== {pkg}: without the fix", flush=True)
            errors, aside, output = run_without(without, pkg, passing, hooks, deadline)
            if errors:
                names = [n for n in missing_identifiers(errors) if n not in aside]
                exported = [n for n in names if n[0].isupper()]
                unexported = [n for n in names if not n[0].isupper()]
                print("  Some tests do not compile without the fix:")
                for path, message in errors[:20]:
                    print(f"    {path}: {message}")
                ran = [t for t in passing if t.base != "BUILD FAIL"]
                if aside and ran:
                    print(f"  Set those aside and ran the other {len(ran)} test(s).")
                if exported and not unexported:
                    print(
                        f"  Accepted: they call exported API the fix adds ({', '.join(exported)})."
                    )
                    compile_only.append((pkg, exported))
                else:
                    reason = (
                        f"they call unexported code the fix adds or changes ({', '.join(unexported)})"
                        if unexported
                        else "the compile errors name no identifier the fix adds"
                    )
                    print(f"  Inconclusive: {reason}.")
                    inconclusive.append((pkg, reason))
            failing = [t for t in passing if t.base == "FAIL"]
            if failing:
                runtime.extend(failing)
                print(f"  {', '.join(t.label for t in failing)} fail without the fix:")
                print(
                    "\n".join(
                        "    " + line for line in failure_excerpt(output, failing[0])
                    )
                )
            elif any(t.base == "PASS" for t in passing):
                print("  The tests that ran pass without the fix too.")

        print("\nResults:")
        print_table(tests)
        if runtime:
            print(
                f"\nPASS: {len(runtime)} test(s) pass with the fix and fail without it."
            )
            return 0
        if compile_only:
            print(
                "\nPASS (compile-only): the tests need exported API the fix adds, so they "
                "cannot run without it. Reviewers: check they reach the bug's path."
            )
            return 0
        if suites:
            print(
                "\nPASS (unverified): no Go test fails without the fix, but the MR adds or "
                "changes regression suites, which this job does not yet run without the "
                "fix. Reviewers: check a suite fails without it."
            )
            return 0
        print("\nFAIL: no changed test passes with the fix and fails without it.")
        for pkg, reason in inconclusive:
            print(f"  {pkg}: the tests do not compile without the fix: {reason}.")
        both = [t for t in tests if t.head == "PASS" and t.base == "PASS"]
        if both:
            print(
                f"  {len(both)} test(s) pass without the fix too, so they do not show the bug."
            )
        if any(t.head == "PASS" and t.base in (None, OUT_OF_TIME) for t in tests):
            print(f"  The {budget:g} minute budget ran out before every test ran.")
        if not any(t.head == "PASS" for t in tests):
            print("  No changed test passes at the MR head.")
        return 1
    except InfraError as exc:
        print(
            f"\nfix-repro-guard: go could not fetch modules ({exc}); retrying is safe."
        )
        return EX_TEMPFAIL
    finally:
        for path in trees:
            remove_worktree(path)
        shutil.rmtree(tmp_root, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())

import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "fix-repro-guard.py"
_spec = importlib.util.spec_from_file_location("fix_repro_guard", SCRIPT)
frg = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(frg)

GO_MOD = "module example.com/fx\n\ngo 1.21\n"
# Clamp is the code under fix: it should cap v at hi, but the bug lets v through.
BUGGY = "package fx\n\nfunc Clamp(v, hi int) int {\n\treturn v\n}\n"
FIXED = (
    "package fx\n\nfunc Clamp(v, hi int) int {\n\tif v > hi {\n\t\treturn hi\n\t}\n"
    "\treturn v\n}\n"
)
EXISTING_TEST = (
    'package fx\n\nimport "testing"\n\n'
    "func TestClampSmall(t *testing.T) {\n\tif Clamp(1, 5) != 1 {\n\t\tt.Fatal(1)\n\t}\n}\n"
)
REPRO = (
    "\nfunc TestClampCaps(t *testing.T) {\n\tif got := Clamp(9, 5); got != 5 {\n"
    '\t\tt.Fatalf("Clamp(9, 5) = %d", got)\n\t}\n}\n'
)
WEAK = "\nfunc TestClampAgain(t *testing.T) {\n\tif Clamp(2, 5) != 2 {\n\t\tt.Fatal(2)\n\t}\n}\n"


class ClassifyTest(unittest.TestCase):
    def test_titles(self):
        fixes = [
            "fix(bifrost/utxo): send maxfeerate in BTC/kvB",
            "fix: cap rounded bond rewards",
            "Draft: fix(thorchain): stop LP unit overflow",
            "[fix] V3 Migration",
            "[Patch] Querier countSigners !final check",
            "[Security] Division by zero panic",
            "[gaia] Fix Nil Panic",
            "Bifrost: Fix UTXO duplicate observation cache toggling",
            "Fix chains determinism",
            "hotfix for 3.20.1 lineage",
            "[BUG] multiple affiliates re-order fees",
        ]
        for title in fixes:
            with self.subTest(title):
                self.assertTrue(frg.classify_subject(title), title)
        not_fixes = [
            "feat(bifrost): add XRP batch support",
            "fix(ci): retry the dind pull",
            "fix(test): deflake observer test",
            "fix: lint",
            "Fix flaky blockscanner test",
            "Fix typo in docs",
            "Revert: [fix] Unspent UTXO Race",
            "Batch: resolve issues #2983, #2981",
            "perf(querier): cut API swap quote simulation cost",
            "fixup! feat: thing",
            "Prefix memos with a version",
        ]
        for title in not_fixes:
            with self.subTest(title):
                self.assertIsNone(frg.classify_subject(title), title)

    def test_commits_count_only_in_explicit_forms(self):
        self.assertIsNone(frg.classify_subject("Fix review comments", title=False))
        self.assertIsNone(frg.classify_subject("Fix the swap math", title=False))
        self.assertTrue(frg.classify_subject("fix(swap): round down", title=False))
        is_fix, why = frg.classify(
            "Batch: resolve issues #1", ["wip", "fix(swap): round down"], []
        )
        self.assertTrue(is_fix)
        self.assertTrue("fix(swap): round down" in why, why)

    def test_labels(self):
        for label in ("bug", "security", "caused-mainnet-issue", "Security"):
            with self.subTest(label):
                self.assertTrue(frg.classify("Batch: resolve #1", [], [label])[0])
        self.assertFalse(frg.classify("Batch: resolve #1", [], ["priority::1"])[0])


class ParseGoTest(unittest.TestCase):
    SRC = (
        "package x\n\n"
        'import (\n\t"testing"\n)\n\n'
        "// TestPlain has a doc comment\n"
        "func TestPlain(t *testing.T) {\n\ts := `\nfunc NotADecl() {\n`\n\t_ = s // }\n}\n\n"
        "func (s *SwapSuite) TestSwap(c *C) { c.Assert(1, Equals, 1) }\n"
        "func (s *DenomSuite) TestDenom() {}\n"
        "func (s *SwapSuite) SetUpTest(c *C) {}\n"
        "func (s *SwapSuite) TestgetPairs(c *C) {}\n"
        "func (s *DenomSuite) TestgetDenom() {}\n"
        "func Testlower(t *testing.T) {}\n"
        "func TestMain(m *testing.M) {}\n"
        "func BenchmarkX(b *testing.B) {}\n"
        "var cases = []int{\n\t1,\n}\n"
        'var (\n\tfoo = 1\n\tbar = map[string]int{\n\t\t"a": 1,\n\t}\n)\n'
        "type fixture struct{ a int }\n"
    )

    def test_decls_and_kinds(self):
        decls = frg.parse_go(self.SRC)
        kinds = {d.name: d.kind for d in decls if d.name}
        self.assertEqual(kinds["TestPlain"], "plain")
        self.assertEqual(kinds["TestSwap"], "gocheck")
        self.assertEqual(kinds["TestDenom"], "testify")
        # gocheck and testify run any method starting with Test; go test does not.
        self.assertEqual(kinds["TestgetPairs"], "gocheck")
        self.assertEqual(kinds["TestgetDenom"], "testify")
        for name in ("SetUpTest", "Testlower", "TestMain", "BenchmarkX"):
            self.assertIsNone(kinds[name], name)
        self.assertFalse("NotADecl" in kinds)
        names = [n for d in decls if not d.name for n in d.names]
        self.assertEqual(names, ["cases", "foo", "bar", "fixture"])

    def test_comment_and_whitespace_changes_do_not_count(self):
        before = {d.key: d.norm for d in frg.parse_go(self.SRC)}
        edited = self.SRC.replace("// TestPlain has", "// TestPlain now has").replace(
            "{ c.Assert(1, Equals, 1) }", "{\n\tc.Assert(1, Equals, 1) // same\n}"
        )
        after = {d.key: d.norm for d in frg.parse_go(edited)}
        self.assertEqual(before, after)

    def test_whitespace_inside_literals_counts(self):
        src = 'package x\n\nfunc TestA(t *testing.T) {\n\tcheck("a b", `x\ny`)\n}\n'
        before = {d.key: d.norm for d in frg.parse_go(src)}
        for edited in (
            src.replace('"a b"', '"a  b"'),
            src.replace("`x\ny`", "`x\n\n  y`"),
        ):
            with self.subTest(edited):
                after = {d.key: d.norm for d in frg.parse_go(edited)}
                self.assertNotEqual(before, after)
        # Whitespace between tokens still does not count.
        spaced = src.replace("\tcheck", "\n\t\t  check").replace(", `", ",   `")
        self.assertEqual(before, {d.key: d.norm for d in frg.parse_go(spaced)})

    def test_tag_configs_follow_ci(self):
        self.assertEqual(frg.tag_configs("x/thorchain/keeper"), ["mocknet"])
        self.assertEqual(frg.tag_configs("x/thorchain"), ["mocknet", "mainnet"])
        self.assertEqual(
            frg.tag_configs("common"), ["mocknet", "stagenet", "chainnet", "mainnet"]
        )
        self.assertEqual(
            frg.tag_configs("bifrost/pkg/chainclients/utxo/zcash"),
            ["mocknet", "mainnet"],
        )

    def test_fixture_references(self):
        decl = frg.parse_go(
            "package z\n\nfunc TestV(t *testing.T) {\n"
            '\tos.ReadFile("testdata/v6/vectors.json")\n'
            '\tload("../../test/fixtures/ltc/", "block.json")\n}\n'
        )[0]
        for fixture, hit in (
            ("bifrost/z/testdata/v6/vectors.json", True),
            ("bifrost/z/testdata/v5/vectors.json", False),
            ("test/fixtures/ltc/tx.json", True),
            ("test/fixtures/btc/block.json", True),
            ("test/fixtures/btc/tx.json", False),
        ):
            with self.subTest(fixture):
                self.assertEqual(
                    frg.references_fixture(decl, fixture, "bifrost/z"), hit
                )

    def test_fixtures_of_one_package_parse_it_once(self):
        src = (
            "package fx\n\nfunc TestA(t *testing.T) {\n"
            '\tload("a.json")\n\tload("b.json")\n}\n'
        )
        calls = []

        def package_tests(tree, pkg):
            calls.append(pkg)
            return frg.parse_go(src), {"gocheck": [], "testify": {}}

        real = frg.package_tests, frg.fixture_packages
        frg.package_tests = package_tests
        frg.fixture_packages = lambda tree, fixture, nested: (["fx"], None)
        try:
            by_pkg = frg.changed_tests(
                "base", "head", [], "/", ["fx/a.json", "fx/b.json"]
            )
        finally:
            frg.package_tests, frg.fixture_packages = real
        self.assertEqual(calls, ["fx"])
        self.assertEqual([t.name for t in by_pkg["fx"][0]], ["TestA"])

    def test_set_aside_writes_only_the_package_under_comparison(self):
        decl = "package fx\n\nfunc TestA(t *testing.T) {\n\tnope()\n}\n"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tree = root / "tree"
            (tree / "fx").mkdir(parents=True)
            outside = root / "outside_test.go"
            outside.write_text(decl)
            (tree / "fx" / "link_test.go").symlink_to(outside)
            for path in (str(outside), "../outside_test.go", "fx/link_test.go"):
                with self.subTest(path):
                    keys, _ = frg.set_aside(
                        str(tree), "fx", [(path, 4, "undefined: nope")]
                    )
                    self.assertEqual(keys, set())
                    self.assertEqual(outside.read_text(), decl)
            (tree / "fx" / "a_test.go").write_text(decl)
            keys, _ = frg.set_aside(
                str(tree), "fx", [("fx/a_test.go", 4, "undefined: nope")]
            )
            self.assertEqual(keys, {(None, "TestA")})
            # A package directory that is a symlink out of the tree.
            elsewhere = root / "elsewhere"
            elsewhere.mkdir()
            (elsewhere / "b_test.go").write_text(decl)
            (tree / "fy").symlink_to(elsewhere)
            keys, _ = frg.set_aside(
                str(tree), "fy", [("fy/b_test.go", 4, "undefined: nope")]
            )
            self.assertEqual(keys, set())
            self.assertEqual((elsewhere / "b_test.go").read_text(), decl)

    def test_each_tag_group_starts_from_the_original_test_files(self):
        src = (
            "package fx\n\nfunc TestA(t *testing.T) {\n}\n\n"
            "func TestB(t *testing.T) {\n\tmocknetOnly()\n}\n"
        )
        a = frg.Test("fx", "plain", "TestA")
        b = frg.Test("fx", "plain", "TestB")
        a.tags, b.tags = "mocknet", "mainnet"
        seen = []

        def run_package(tree, pkg, todo, hooks, left, tags):
            text = Path(tree, "fx", "a_test.go").read_text()
            seen.append((tags, "TestB" in text))
            if tags == "mocknet" and "TestB" in text:
                # TestB does not build under mocknet without the fix.
                return {}, True, "fx/a_test.go:7:2: undefined: mocknetOnly\n"
            return {t: "FAIL" for t in todo}, False, ""

        with tempfile.TemporaryDirectory() as tree:
            Path(tree, "fx").mkdir()
            Path(tree, "fx", "a_test.go").write_text(src)
            real = frg.run_package
            frg.run_package = run_package
            try:
                frg.run_without(tree, "fx", [a, b], {}, frg.time.monotonic() + 60)
            finally:
                frg.run_package = real
            self.assertEqual(Path(tree, "fx", "a_test.go").read_text(), src)
        self.assertEqual(
            seen, [("mocknet", True), ("mocknet", False), ("mainnet", True)]
        )
        self.assertEqual((a.base, b.base), ("FAIL", "FAIL"))

    def test_tests_that_lose_their_setup_are_not_run_without_it(self):
        suite = (
            "package fx\n\nfunc (s *S) SetUpTest(c *C) {\n\tnewHelper()\n}\n\n"
            "func (s *S) TestA(c *C) {\n}\n\nfunc TestB(t *testing.T) {\n}\n"
        )
        main = (
            "package fx\n\nfunc TestMain(m *testing.M) {\n\tnewHelper()\n}\n\n"
            "func (s *S) TestA(c *C) {\n}\n\nfunc TestB(t *testing.T) {\n}\n"
        )
        for name, src, b_base in (
            ("suite", suite, "FAIL"),
            ("TestMain", main, "BUILD FAIL"),
        ):
            with self.subTest(name):
                a = frg.Test("fx", "gocheck", "TestA", "S")
                b = frg.Test("fx", "plain", "TestB")
                a.tags = b.tags = "mocknet"
                runs = []

                def run_package(tree, pkg, todo, hooks, left, tags):
                    runs.append([t.name for t in todo])
                    if "newHelper" in Path(tree, "fx", "a_test.go").read_text():
                        return {}, True, "fx/a_test.go:4:2: undefined: newHelper\n"
                    return {t: "FAIL" for t in todo}, False, ""

                with tempfile.TemporaryDirectory() as tree:
                    Path(tree, "fx").mkdir()
                    Path(tree, "fx", "a_test.go").write_text(src)
                    real = frg.run_package
                    frg.run_package = run_package
                    try:
                        frg.run_without(
                            tree, "fx", [a, b], {}, frg.time.monotonic() + 60
                        )
                    finally:
                        frg.run_package = real
                self.assertEqual((a.base, b.base), ("BUILD FAIL", b_base))
                self.assertEqual(runs[1:], [["TestB"]] if b_base == "FAIL" else [])

    def test_guard_time_limit_is_not_a_test_failure(self):
        test = frg.Test("fx", "plain", "TestClampCaps")
        real = frg.go_test
        frg.go_test = lambda *args, **kwargs: (None, "(go test killed)\n")
        try:
            results, failed, _ = frg.run_package("/", "fx", [test], {}, 60)
        finally:
            frg.go_test = real
        self.assertFalse(failed)
        self.assertEqual(results[test], frg.OUT_OF_TIME)

    def test_go_test_output_and_compile_errors(self):
        errors = frg.compile_errors(
            "# example.com/fx [example.com/fx.test]\n"
            "./a_test.go:5:9: undefined: clampHelper\n"
            "./a_test.go:6:9: undefined: keeper.NewThing\n"
            "./b_test.go:7:3: s.mgr.Foo undefined (type *M has no field or method Foo)\n"
            "./b_test.go:8:3: unknown field MaxGas in struct literal of type TxOutItem\n"
            "./b_test.go:9:3: not enough arguments in call to s.k.SetPool\n"
            "./b_test.go:10:3: assignment mismatch: 2 variables but s.Bar returns 1 value\n"
            "    a_test.go:12: a t.Log line is not a compile error\n"
            "FAIL\texample.com/fx [build failed]\n"
        )
        self.assertEqual(len(errors), 6)
        self.assertEqual(
            frg.missing_identifiers(errors),
            ["clampHelper", "NewThing", "Foo", "MaxGas", "SetPool", "Bar"],
        )
        out = (
            "=== RUN   TestPackage\n"
            "PASS: swap_test.go:10: SwapSuite.TestA\t0.001s\n"
            "FAIL: swap_test.go:20: SwapSuite.TestB\n"
            "MISS: swap_test.go:30: SwapSuite.TestC\n"
            "FAIL EXPECTED: swap_test.go:40: SwapSuite.TestD\t0.001s\n"
            "--- FAIL: TestPackage (0.01s)\n"
            "    --- PASS: TestHook/TestE (0.00s)\n"
        )
        got = {
            f"{m[2]}.{m[3]}": frg.STATUS[m[1]] for m in frg.CHECK_RESULT.finditer(out)
        }
        self.assertEqual(
            got,
            {
                "SwapSuite.TestA": "PASS",
                "SwapSuite.TestB": "FAIL",
                "SwapSuite.TestC": "FAIL",
                "SwapSuite.TestD": "PASS",
            },
        )
        plain = {m[2]: m[1] for m in frg.PLAIN_RESULT.finditer(out)}
        self.assertEqual(plain, {"TestPackage": "FAIL", "TestHook/TestE": "PASS"})


@unittest.skipUnless(shutil.which("go"), "needs the go tool")
class FixReproGuardTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.git("init", "-q")
        self.git("config", "user.email", "test@example.com")
        self.git("config", "user.name", "Test")
        self.write("go.mod", GO_MOD)
        self.write("fx/clamp.go", BUGGY)
        self.write("fx/clamp_test.go", EXISTING_TEST)
        self.write("test/regression/suites/core/x.yaml", "type: env\n")
        self.base = self.commit("base")

    def tearDown(self):
        self.tmp.cleanup()

    def git(self, *args):
        return subprocess.run(
            ["git", *args], cwd=self.root, check=True, capture_output=True, text=True
        ).stdout.strip()

    def write(self, path, text):
        (self.root / path).parent.mkdir(parents=True, exist_ok=True)
        (self.root / path).write_text(text)

    def commit(self, message):
        self.git("add", "-A")
        self.git("commit", "-qm", message)
        return self.git("rev-parse", "HEAD")

    def guard(
        self, title="fix(fx): cap Clamp at hi", labels="", commit=True, ci=None, args=()
    ):
        head = self.commit(title) if commit else self.git("rev-parse", "HEAD")
        env = {k: v for k, v in os.environ.items() if not k.startswith("CI_")}
        env.update(GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="", GOPROXY="off")
        env["CI_MERGE_REQUEST_LABELS"] = labels
        cmd = [sys.executable, str(SCRIPT), "--base", self.base, "--head", head]
        if ci is None:
            cmd += ["--title", title]
        else:
            env.update(ci, CI_COMMIT_SHA=head)
            del env["CI_MERGE_REQUEST_LABELS"]
        return subprocess.run(
            [*cmd, *args], cwd=self.root, env=env, capture_output=True, text=True
        )

    def assertOut(self, text, result):
        self.assertTrue(text in result.stdout, result.stdout + result.stderr)

    def test_failing_first_test_passes(self):
        self.write("fx/clamp.go", FIXED)
        self.write("fx/clamp_test.go", EXISTING_TEST + REPRO)
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertOut("Bug fix: title", result)
        self.assertRegex(result.stdout, r"\n  fx +TestClampCaps +PASS +FAIL +changed\n")
        self.assertOut("Clamp(9, 5) = 9", result)
        self.assertOut("PASS: 1 test(s) pass with the fix and fail without it.", result)
        self.assertFalse("TestClampSmall" in result.stdout, result.stdout)
        # The worktrees it made are gone.
        self.assertEqual(self.git("worktree", "list").count("\n"), 0)

    def test_runs_in_a_worktree_when_the_checkout_is_not_the_head(self):
        self.write("fx/clamp.go", FIXED)
        self.write("fx/clamp_test.go", EXISTING_TEST + REPRO)
        head = self.commit("fix")
        self.git("checkout", "-q", self.base)
        env = {k: v for k, v in os.environ.items() if not k.startswith("CI_")}
        result = subprocess.run(
            [sys.executable, str(SCRIPT), "--base", self.base, "--head", head],
            cwd=self.root,
            env={**env, "CI_MERGE_REQUEST_LABELS": "bug", "GOTOOLCHAIN": "local"},
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertOut("Bug fix: label bug", result)
        self.assertEqual(self.git("rev-parse", "HEAD"), self.base)

    def test_fix_without_a_test_fails_until_labelled(self):
        self.write("fx/clamp.go", FIXED)
        result = self.guard()
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertOut(
            "adds or changes no Go test, test fixture or regression suite", result
        )
        self.assertOut("no-repro-test label", result)
        self.git("reset", "-q", "--soft", "HEAD~1")
        result = self.guard(labels="priority::1,no-repro-test")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut("The MR has the no-repro-test label", result)

    def test_test_that_passes_without_the_fix_fails(self):
        self.write("fx/clamp.go", FIXED)
        self.write("fx/clamp_test.go", EXISTING_TEST + WEAK)
        result = self.guard()
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertRegex(
            result.stdout, r"\n  fx +TestClampAgain +PASS +PASS +changed\n"
        )
        self.assertOut("1 test(s) pass without the fix too", result)
        self.assertOut("How to fix:", result)

    def test_test_of_a_new_unexported_helper_is_inconclusive(self):
        self.write(
            "fx/clamp.go",
            FIXED.replace(
                "func Clamp", "func capAt(v, hi int) int { return hi }\n\nfunc Clamp"
            ),
        )
        self.write(
            "fx/clamp_test.go",
            EXISTING_TEST
            + "\nfunc TestCapAt(t *testing.T) {\n\tif capAt(9, 5) != 5 {\n\t\tt.Fatal(9)\n\t}\n}\n",
        )
        result = self.guard()
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertOut("undefined: capAt", result)
        self.assertOut(
            "they call unexported code the fix adds or changes (capAt)", result
        )

    def test_test_of_a_new_helper_does_not_stop_a_real_repro(self):
        self.write(
            "fx/clamp.go",
            FIXED.replace(
                "func Clamp", "func capAt(v, hi int) int { return hi }\n\nfunc Clamp"
            ),
        )
        self.write(
            "fx/clamp_test.go",
            EXISTING_TEST
            + "\nfunc TestCapAt(t *testing.T) {\n\tif capAt(9, 5) != 5 {\n\t\tt.Fatal(9)\n\t}\n}\n"
            + REPRO,
        )
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut("undefined: capAt", result)
        self.assertOut("Set those aside and ran the other 1 test(s).", result)
        self.assertRegex(result.stdout, r"\n  fx +TestClampCaps +PASS +FAIL +changed\n")
        self.assertRegex(
            result.stdout, r"\n  fx +TestCapAt +PASS +BUILD FAIL +changed\n"
        )

    def test_changed_fixture_brings_in_the_tests_that_read_it(self):
        file_test = (
            'package fx\n\nimport (\n\t"encoding/json"\n\t"os"\n\t"testing"\n)\n\n'
            "func TestClampFile(t *testing.T) {\n"
            '\traw, err := os.ReadFile("testdata/cases.json")\n'
            "\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            "\tvar cases [][3]int\n"
            "\tif err := json.Unmarshal(raw, &cases); err != nil {\n\t\tt.Fatal(err)\n\t}\n"
            "\tfor _, c := range cases {\n"
            "\t\tif Clamp(c[0], c[1]) != c[2] {\n\t\t\tt.Fatal(c)\n\t\t}\n\t}\n}\n"
        )
        self.write("fx/file_test.go", file_test)
        self.write("fx/testdata/cases.json", "[[1, 5, 1]]\n")
        self.base = self.commit("file")
        self.write("fx/clamp.go", FIXED)
        self.write("fx/testdata/cases.json", "[[1, 5, 1], [9, 5, 5]]\n")
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut(
            "fx  TestClampFile  (uses changed fixture fx/testdata/cases.json)", result
        )
        self.assertRegex(result.stdout, r"\n  fx +TestClampFile +PASS +FAIL +uses")

    def test_mainnet_only_test_runs_under_mainnet(self):
        # common is a package CI also tests with -tags=mainnet.
        self.git("mv", "fx", "common")
        for name in ("clamp.go", "clamp_test.go"):
            path = self.root / "common" / name
            path.write_text(path.read_text().replace("package fx", "package common"))
        self.base = self.commit("move")
        self.write("common/clamp.go", FIXED.replace("package fx", "package common"))
        self.write(
            "common/clamp_mainnet_test.go",
            "//go:build mainnet\n\n"
            + (EXISTING_TEST.split("\nfunc")[0] + REPRO).replace(
                "package fx", "package common"
            ),
        )
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut("trying -tags=mainnet", result)
        self.assertRegex(
            result.stdout, r"\n  common +TestClampCaps +PASS +FAIL +changed\n"
        )

    def test_trigger_branch_pipeline_reads_the_mr_labels(self):
        self.write("fx/clamp.go", FIXED)
        head = self.commit("fix(fx): cap Clamp at hi")
        api = self.root / "api"
        mr = api / "projects" / "p" / "merge_requests" / "7"
        mr.parent.mkdir(parents=True)
        ci = {
            "CI_COMMIT_REF_NAME": "trigger-ci-mr-7-fork-branch",
            "CI_API_V4_URL": api.as_uri(),
            "CI_PROJECT_ID": "p",
        }
        for sha, code in ((head, 0), ("0" * 40, 1)):
            with self.subTest(sha=sha):
                mr.write_text(
                    json.dumps(
                        {
                            "iid": 7,
                            "title": "Fix Clamp",
                            "labels": ["no-repro-test"],
                            "sha": sha,
                            "target_branch": "develop",
                        }
                    )
                )
                result = self.guard(commit=False, ci=ci)
                self.assertEqual(result.returncode, code, result.stdout + result.stderr)
                self.assertOut("Branch pipeline for !7", result)
                self.assertOut("Bug fix: title 'Fix Clamp'", result)
        self.assertOut("so its labels do not apply", result)

    def test_test_of_new_exported_api_is_accepted_compile_only(self):
        self.write("fx/clamp.go", FIXED + "\nfunc ClampAll(vs []int, hi int) {}\n")
        self.write(
            "fx/clamp_test.go",
            EXISTING_TEST
            + "\nfunc TestClampAll(t *testing.T) {\n\tClampAll(nil, 1)\n}\n",
        )
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut(
            "Accepted: they call exported API the fix adds (ClampAll)", result
        )
        self.assertOut("PASS (compile-only)", result)

    def test_changed_table_brings_in_the_tests_that_use_it(self):
        table_test = (
            'package fx\n\nimport "testing"\n\n'
            "var cases = [][3]int{\n\t{1, 5, 1},\n}\n\n"
            "func TestClampTable(t *testing.T) {\n\tfor _, c := range cases {\n"
            "\t\tif Clamp(c[0], c[1]) != c[2] {\n\t\t\tt.Fatal(c)\n\t\t}\n\t}\n}\n"
        )
        self.write("fx/table_test.go", table_test)
        self.base = self.commit("table")
        self.write("fx/clamp.go", FIXED)
        self.write(
            "fx/table_test.go",
            table_test.replace("{1, 5, 1},", "{1, 5, 1},\n\t{9, 5, 5},"),
        )
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut("fx  TestClampTable  (uses changed helper cases)", result)

    def test_not_a_fix_or_no_go_change_is_skipped(self):
        self.write("fx/clamp.go", FIXED)
        result = self.guard(title="feat(fx): clamp")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut("Not a bug fix", result)
        self.git("reset", "-q", "--hard", self.base)
        self.write("fx/clamp_test.go", EXISTING_TEST + WEAK)
        self.write("README.md", "docs\n")
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut("changes no Go code outside tests", result)

    def test_regression_suite_alone_passes_unverified(self):
        self.write("fx/clamp.go", FIXED)
        self.write("test/regression/suites/core/clamp.yaml", "type: env\n")
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertOut("test/regression/suites/core/clamp.yaml", result)
        self.assertOut("PASS (unverified)", result)


if __name__ == "__main__":
    unittest.main()

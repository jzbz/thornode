package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTree writes files (relative path -> content) under a temp root.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// fixture is a miniature repository with every kind of gate read and suite
// setting the tool understands.
var fixture = map[string]string{
	"constants/constant_values.go": `package constants
type ConstantName int
const (
	EnableFoo ConstantName = iota
	EnableBar
	HaltBaz
	PauseOnSlashThreshold
	MaxThings
	FooGuard
	EnableUnread
	BarGuard
)
`,
	"constants/constants_v1.go": `package constants
func NewConstantValue() *ConstantVals {
	return &ConstantVals{
		int64values: map[ConstantName]int64{
			EnableFoo:             0,
			EnableBar:             1,
			HaltBaz:               0,
			PauseOnSlashThreshold: 100_00000000,
			MaxThings:             1,
			FooGuard:              1,
			EnableUnread:          0,
			BarGuard:              1,
		},
	}
}
`,
	"constants/constants_mocknet.go": `//go:build mocknet
package constants
func init() {
	int64Overrides = map[ConstantName]int64{
		EnableFoo: 1,
	}
}
`,
	"constants/mimir_strings.go": `package constants
const (
	MimirKeyWidgetHalt = "WidgetHalt"
	MimirKeyNotAGate   = "WidgetLimit"
)
`,
	"x/thorchain/reads.go": `package thorchain
func reads(k K, ctx C) {
	_ = k.GetConfigInt64(ctx, constants.EnableFoo)
	_ = k.GetConfigInt64(ctx, constants.PauseOnSlashThreshold) // quantity, not a gate
	_ = k.GetConfigInt64(ctx, constants.MaxThings)             // not a gate name
	_, _ = k.GetMimir(ctx, constants.MimirKeyWidgetHalt)
	_, _ = k.GetMimir(ctx, constants.MimirKeyNotAGate)
	_, _ = k.GetMimir(ctx, "HALTEVERYTHING")
	_, _ = k.GetMimir(ctx, fmt.Sprintf("Halt%sChain", chain)) // templated, skipped
	const stopWidgetKey = "StopWidget"
	_, _ = k.GetMimir(ctx, stopWidgetKey) // local string const
	var varKey = "StopVariable"
	_, _ = k.GetMimir(ctx, varKey) // variable, skipped
}
`,
	"x/thorchain/keeper/v1/wrapper.go": `package keeperv1
func (k KVStore) BarEnabled(ctx C) bool {
	key := constants.EnableBar
	return k.GetConfigInt64(ctx, key) > 0
}
func (k KVStore) Guarded(ctx C) bool { return k.GetConfigInt64(ctx, constants.FooGuard) > 0 }
func (k KVStore) Baz(ctx C) bool     { return k.GetConfigInt64(ctx, constants.HaltBaz) > 0 }
func (k KVStore) Bar(ctx C) bool     { return k.GetConfigInt64(ctx, constants.BarGuard) > 0 }
`,
	"x/thorchain/reads_test.go": `package thorchain
func readsInTest(k K, ctx C) { _ = k.GetConfigInt64(ctx, constants.EnableUnread) }
`,
	"test/regression/templates/state.yaml": `type: state
genesis:
  app_state:
    thorchain:
      mimirs:
        - key: WIDGETHALT
          value: "0"
`,
	"test/regression/suites/a/env.yaml": `type: env
key: ENABLE_FOO
value: "0"
---
type: env
key: BAR_GUARD
value: "-1"
---
type: env
key: STOP_WIDGET
value: "-1"
---
{{ template "state.yaml" }}
---
type: create-blocks
count: 1
`,
	"test/regression/suites/b.yaml": `{{ template "state.yaml" }}
---
type: tx-mimir
key: WidgetHalt
value: ${HEIGHT=5}
signer: {{ addr_thor_dog }}
---
type: tx-mimir
key: EnableBar
value: -1
signer: {{ addr_thor_dog }}
---
type: tx-mimir
key: HaltBaz
value: ${HEIGHT}
signer: {{ addr_thor_dog }}
---
type: check
endpoint: http://localhost:1317/thorchain/mimir
asserts:
  - .HALTBAZ == 5
`,
}

func coverageByKey(t *testing.T, root string) map[string]Coverage {
	t.Helper()
	cov, err := run(root)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Coverage{}
	for _, c := range cov {
		out[c.Gate.Key] = c
	}
	return out
}

func TestScanGates(t *testing.T) {
	cov := coverageByKey(t, writeTree(t, fixture))

	var keys []string
	for k := range cov {
		keys = append(keys, k)
	}
	want := []string{"BarGuard", "EnableBar", "EnableFoo", "FooGuard", "HALTEVERYTHING", "HaltBaz", "StopWidget", "WidgetHalt"}
	if len(cov) != len(want) {
		t.Fatalf("gates = %v, want %v", keys, want)
	}
	for _, k := range want {
		if _, ok := cov[k]; !ok {
			t.Errorf("gate %s not found (got %v)", k, keys)
		}
	}

	// the mocknet override wins over the v1 default
	if g := cov["EnableFoo"].Gate; g.Default != 1 || g.MainnetDefault != 0 {
		t.Errorf("EnableFoo defaults = %d/%d, want 1/0", g.Default, g.MainnetDefault)
	}
	// keys with no constant default to an unset mimir
	if g := cov["WidgetHalt"].Gate; g.Default != -1 {
		t.Errorf("WidgetHalt default = %d, want -1", g.Default)
	}
}

func TestCoverage(t *testing.T) {
	cov := coverageByKey(t, writeTree(t, fixture))

	cases := []struct {
		key     string
		on, off string
	}{
		// default on (mocknet), env override turns it off
		{"EnableFoo", "(default)", "a/env.yaml"},
		// a -1 tx-mimir only withdraws the vote, so it adds no state
		{"EnableBar", "(default)", ""},
		// a -1 env override replaces the constant, so the gate runs off
		{"BarGuard", "(default)", "a/env.yaml"},
		// set on via a ${VAR} reference, off by default
		{"HaltBaz", "b.yaml", "(default)"},
		// genesis mimir from a template sets it off, b.yaml turns it on
		{"WidgetHalt", "b.yaml", "(default) a/env.yaml b.yaml"},
		{"FooGuard", "(default)", ""},
		{"HALTEVERYTHING", "", "(default)"},
		// a -1 env override of a mimir-only key reads as unset (the default)
		{"StopWidget", "", "(default) a/env.yaml"},
	}
	for _, tc := range cases {
		c := cov[tc.key]
		if got := strings.Join(c.On, " "); got != tc.on {
			t.Errorf("%s on = %q, want %q", tc.key, got, tc.on)
		}
		if got := strings.Join(c.Off, " "); got != tc.off {
			t.Errorf("%s off = %q, want %q", tc.key, got, tc.off)
		}
	}
}

func TestCheckBaseline(t *testing.T) {
	root := writeTree(t, fixture)
	cov, err := run(root)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err = writeBaseline(&buf, baselineFor(cov)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "baseline.txt")
	if err = os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	baseline, err := readBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	wantBaseline := map[string]string{
		"EnableBar":      "off",
		"FooGuard":       "off",
		"HALTEVERYTHING": "on",
		"StopWidget":     "on",
	}
	if len(baseline) != len(wantBaseline) {
		t.Fatalf("baseline = %v, want %v", baseline, wantBaseline)
	}
	for k, v := range wantBaseline {
		if baseline[k] != v {
			t.Errorf("baseline[%s] = %q, want %q", k, baseline[k], v)
		}
	}

	// a freshly written baseline passes
	if p := checkBaseline(cov, baseline); len(p) != 0 {
		t.Fatalf("problems with a fresh baseline: %v", p)
	}

	// a new gap fails
	delete(baseline, "FooGuard")
	p := checkBaseline(cov, baseline)
	if len(p) != 1 || !strings.Contains(p[0], "FooGuard: no regression suite runs this gate off") {
		t.Errorf("new gap problems = %v", p)
	}
	baseline["FooGuard"] = "off"

	// a closed gap fails until the baseline is regenerated
	baseline["HaltBaz"] = "on"
	p = checkBaseline(cov, baseline)
	if len(p) != 1 || !strings.Contains(p[0], "HaltBaz: now covered both on and off") {
		t.Errorf("closed gap problems = %v", p)
	}
	delete(baseline, "HaltBaz")

	// a changed gap fails
	baseline["EnableBar"] = "on,off"
	p = checkBaseline(cov, baseline)
	if len(p) != 1 || !strings.Contains(p[0], "EnableBar: baseline says missing=on,off") {
		t.Errorf("changed gap problems = %v", p)
	}
	baseline["EnableBar"] = "off"

	// a gate that is no longer read fails
	baseline["EnableGone"] = "on"
	p = checkBaseline(cov, baseline)
	if len(p) != 1 || !strings.Contains(p[0], "EnableGone: in the baseline but no longer read") {
		t.Errorf("removed gate problems = %v", p)
	}
}

func TestReadBaselineRejectsMalformedLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.txt")
	if err := os.WriteFile(path, []byte("# comment\nEnableFoo on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBaseline(path); err == nil {
		t.Fatal("expected an error for a line without missing=")
	}
}

// TestRepoBaselineIsCurrent runs the real check over this repository, so a
// new gate without on/off regression coverage also fails the unit tests.
func TestRepoBaselineIsCurrent(t *testing.T) {
	root := filepath.Join("..", "..")
	cov, err := run(root)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := readBaseline(filepath.Join(root, "tools", "mimir-gates", "baseline.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range checkBaseline(cov, baseline) {
		t.Error(p)
	}
}

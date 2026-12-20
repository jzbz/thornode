package main

import (
	"maps"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	acommon "gitlab.com/thorchain/thornode/v3/test/simulation/actors/common"
)

func TestMocknetValidatorNamesMatchMnemonics(t *testing.T) {
	if len(acommon.MocknetValidatorNames) != len(mocknetValidatorMnemonics) {
		t.Fatalf("got %d names for %d validator mnemonics", len(acommon.MocknetValidatorNames), len(mocknetValidatorMnemonics))
	}
	for i, name := range acommon.MocknetValidatorNames {
		if !strings.HasPrefix(mocknetValidatorMnemonics[i], name+" ") {
			t.Fatalf("validator %d is named %q but its mnemonic starts %q", i, name, mocknetValidatorMnemonics[i][:8])
		}
	}
}

func TestDivergenceStageRequiresExplicitSelection(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		enabled := map[string]bool{"all": true, "divergence": explicit}
		found := false
		for _, stage := range selectedSimulationStages(enabled) {
			if stage.name == "divergence" {
				found = true
				if stage.defaultOn || stage.constructor == nil {
					t.Fatal("divergence must be an explicit, executable stage")
				}
			}
		}
		if found != explicit || divergenceStageSelected(enabled) != explicit {
			t.Fatalf("divergence selection: explicit=%v found=%v", explicit, found)
		}
	}
	if divergenceStageSelected(map[string]bool{"seed": true, "swaps": true}) {
		t.Fatal("the keysign-failure watcher must only run with the divergence stage")
	}
}

func TestDivergenceStageRunsAfterChurn(t *testing.T) {
	var names []string
	for _, stage := range simulationStages() {
		names = append(names, stage.name)
	}
	assertStageOrder(t, names, "churn", "divergence")
	assertStageOrder(t, names, "divergence", "solvency")
	assertStageOrder(t, names, "divergence", "ragnarok")
}

// The overlay perturbs exactly one validator, the one the stage checks, on the
// host ports the stage probes.
func TestDivergenceOverlayPerturbsOneValidator(t *testing.T) {
	overlay := readRepoFile(t, "build/docker/docker-compose.divergence.yml")
	name := acommon.DivergentValidator
	for _, snippet := range []string{
		"  bifrost-" + name + ":",
		"  bitcoin-" + name + ":",
		"  litecoin-" + name + ":",
		"- 18453:18443",
		"- 38453:38443",
		"-connect=bitcoin:18444",
		"-connect=litecoin:19444",
		"-minrelaytxfee=",
		"-deprecatedrpc=create_bdb",
		"-vbparams=mweb:9999999999:9999999999",
		"BIFROST_CHAINS_BASE_BLOCK_SCANNER_WHITELIST_TOKENS",
	} {
		if !strings.Contains(overlay, snippet) {
			t.Fatalf("divergence overlay must contain %q", snippet)
		}
	}
	// Every bifrost checks BASE solvency on the same, shorter cadence, so the
	// stage's window holds enough BASE report heights; that is the only setting
	// the peers get, and the divergent bifrost carries it too. Compare the parsed
	// services, so a commented-out or extra key cannot pass a text match.
	services := overlayServices(t, overlay)
	divergentEnv := services["bifrost-"+name].Environment
	for key, want := range map[string]string{
		divergenceBaseSolvencyBlocksKey: divergenceBaseSolvencyBlocks,
		"BTC_HOST":                      "bitcoin-" + name + ":18443",
		"LTC_HOST":                      "litecoin-" + name + ":38443",
	} {
		if got := divergentEnv[key]; got != want {
			t.Fatalf("divergent bifrost must set %s=%q, got %q", key, want, got)
		}
	}
	for i, other := range acommon.MocknetValidatorNames {
		if other == name {
			continue
		}
		service := "bifrost-" + other
		if i == 0 {
			service = "bifrost" // the first validator's bifrost has no suffix
		}
		got, ok := services[service]
		want := map[string]string{divergenceBaseSolvencyBlocksKey: divergenceBaseSolvencyBlocks}
		if !ok || len(got.Rest) != 0 || !maps.Equal(got.Environment, want) {
			t.Fatalf("divergence overlay must leave %s at the default except the shared BASE solvency cadence: got %+v", other, got)
		}
	}

	// The divergent BASE whitelist is the default one minus the simulation token.
	compose := readRepoFile(t, "build/docker/docker-compose.yml")
	const key = "BIFROST_CHAINS_BASE_BLOCK_SCANNER_WHITELIST_TOKENS: "
	defaultList := whitelistValue(t, compose, key)
	divergentList := whitelistValue(t, overlay, key)
	const tkn = "0x17aB05351fC94a1a67Bf3f56DdbB941aE6c63E25"
	if !strings.Contains(defaultList, tkn) || strings.Contains(divergentList, tkn) {
		t.Fatalf("only the divergent whitelist must drop %s: default %q, divergent %q", tkn, defaultList, divergentList)
	}
	var kept []string
	for _, addr := range strings.Split(defaultList, ",") {
		if addr != tkn {
			kept = append(kept, addr)
		}
	}
	if strings.Join(kept, ",") != divergentList {
		t.Fatalf("divergent whitelist %q must be the default %q without %s", divergentList, defaultList, tkn)
	}
}

// divergenceBaseSolvencyBlocks is the BASE solvency cadence the overlay gives
// every bifrost: 10 blocks is 30s at mocknet's 3s BASE block time, against
// default.yaml's 100 (5 min), which leaves only one or two BASE report heights
// in cat's whole membership window (churn-in, traffic, drain and soak), within the
// tolerance of two lone reports.
const (
	divergenceBaseSolvencyBlocksKey = "BIFROST_CHAINS_BASE_SOLVENCY_BLOCKS"
	divergenceBaseSolvencyBlocks    = "10"
)

// overlayService is one compose service: its environment, and every other key.
type overlayService struct {
	Environment map[string]string `yaml:"environment"`
	Rest        map[string]any    `yaml:",inline"`
}

// overlayServices parses the overlay's services; yaml.v3 also rejects a
// duplicate key, such as a second LTC_HOST in one environment.
func overlayServices(t *testing.T, file string) map[string]overlayService {
	t.Helper()
	var compose struct {
		Services map[string]overlayService `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(file), &compose); err != nil {
		t.Fatalf("parse divergence overlay: %v", err)
	}
	return compose.Services
}

func whitelistValue(t *testing.T, file, key string) string {
	t.Helper()
	i := strings.Index(file, key)
	if i < 0 {
		t.Fatalf("missing %s", key)
	}
	line := file[i+len(key):]
	line = line[:strings.IndexByte(line, '\n')]
	return strings.Trim(line, `"`)
}

func TestDivergenceMakeTargetUsesOverlayAndStage(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	for _, snippet := range []string{
		"test-simulation-cluster-divergence:",
		"test-simulation-cluster-divergence-native:",
		"stop-mocknet-cluster-divergence:",
		"-f build/docker/docker-compose.divergence.yml",
		"TEST_SIMULATION_DIVERGENCE_STAGES ?= seed,bootstrap,churn,divergence,solvency",
	} {
		if !strings.Contains(makefile, snippet) {
			t.Fatalf("Makefile must contain %q", snippet)
		}
	}
}

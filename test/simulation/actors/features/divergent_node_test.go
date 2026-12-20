package features

import (
	"errors"
	"fmt"
	rand "math/rand/v2"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/common"
	openapi "gitlab.com/thorchain/thornode/v3/openapi/gen"
	acommon "gitlab.com/thorchain/thornode/v3/test/simulation/actors/common"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"

	. "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

func TestEvaluateDaemonDivergence(t *testing.T) {
	btc := divergentDaemon{chain: common.BTCChain, distinctRelayFee: true}
	ltc := divergentDaemon{chain: common.LTCChain}
	shared := daemonState{relayFeeSats: 1000, connections: 1, height: 500}

	if _, err := evaluateDaemonDivergence(btc, shared, daemonState{relayFeeSats: 1000, connections: 1, height: 500}); err == nil ||
		!strings.Contains(err.Error(), "-minrelaytxfee is not applied") {
		t.Fatalf("BTC with the shared relay fee must fail, got %v", err)
	}
	if ready, err := evaluateDaemonDivergence(ltc, shared, daemonState{relayFeeSats: 1000, connections: 1, height: 500}); err != nil || !ready {
		t.Fatalf("LTC may keep the shared relay fee: ready=%v err=%v", ready, err)
	}
	if ready, err := evaluateDaemonDivergence(btc, shared, daemonState{relayFeeSats: 100, connections: 0, height: 500}); err != nil || ready {
		t.Fatalf("an unpeered divergent daemon is not ready: ready=%v err=%v", ready, err)
	}
	if ready, err := evaluateDaemonDivergence(btc, shared, daemonState{relayFeeSats: 100, connections: 1, height: 500 - divergentDaemonMaxLag - 1}); err != nil || ready {
		t.Fatalf("a lagging divergent daemon is not ready: ready=%v err=%v", ready, err)
	}
	if ready, err := evaluateDaemonDivergence(btc, shared, daemonState{relayFeeSats: 100, connections: 1, height: 500 - divergentDaemonMaxLag}); err != nil || !ready {
		t.Fatalf("a synced divergent daemon is ready: ready=%v err=%v", ready, err)
	}
}

func TestCheckDivergentDaemons(t *testing.T) {
	log := zerolog.Nop()
	states := map[string]daemonState{}
	for _, d := range divergentDaemons {
		states[d.sharedHost] = daemonState{relayFeeSats: 1000, connections: 1, height: 100}
		states[d.divergentHost] = daemonState{relayFeeSats: 100, connections: 1, height: 100}
	}
	probe := func(_ common.Chain, host string) (daemonState, error) {
		state, ok := states[host]
		if !ok {
			return daemonState{}, errors.New("connection refused")
		}
		return state, nil
	}
	if res := checkDivergentDaemons(&log, probe); !res.Continue || res.Error != nil {
		t.Fatalf("overlay in effect: got %+v", res)
	}

	// The shared daemon starting up is retried.
	delete(states, divergentDaemons[0].sharedHost)
	if res := checkDivergentDaemons(&log, probe); res.Continue || res.Finish {
		t.Fatalf("shared daemon down must retry: got %+v", res)
	}
	states[divergentDaemons[0].sharedHost] = daemonState{relayFeeSats: 1000, connections: 1, height: 100}

	// Without the overlay there is no divergent daemon: fail with the make target.
	delete(states, divergentDaemons[1].divergentHost)
	res := checkDivergentDaemons(&log, probe)
	if !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "make test-simulation-cluster-divergence") {
		t.Fatalf("missing overlay must fail: got %+v", res)
	}
}

func testNodes(statuses map[string]string) []openapi.Node {
	var nodes []openapi.Node
	for address, status := range statuses {
		nodes = append(nodes, openapi.Node{NodeAddress: address, Status: status, ActiveBlockHeight: 42})
	}
	return nodes
}

func TestDivergentValidatorStatus(t *testing.T) {
	active := thortypes.NodeStatus_Active.String()
	names := map[string]string{"a-dog": "dog", "a-cat": "cat", "a-fox": "fox", "a-pig": "pig"}
	vaults := []openapi.Vault{
		{PubKey: openapi.PtrString("retiring"), Status: thortypes.VaultStatus_RetiringVault.String(), Membership: []string{"pk-cat"}},
		{PubKey: openapi.PtrString("old"), Status: thortypes.VaultStatus_ActiveVault.String(), Membership: []string{"pk-dog"}},
		{PubKey: openapi.PtrString("new"), Status: thortypes.VaultStatus_ActiveVault.String(), Membership: []string{"pk-dog", "pk-cat", "pk-fox", "pk-pig"}},
	}
	nodes := testNodes(map[string]string{"a-dog": active, "a-cat": active, "a-fox": active, "a-pig": active, "a-frog": "Standby"})

	since, activeNames, members, err := divergentValidatorStatus(nodes, vaults, "a-cat", "pk-cat", names)
	if err != nil || since != 42 || len(activeNames) != 4 || activeNames["a-cat"] != "cat" ||
		len(members) != 1 || !members["new"] {
		t.Fatalf("got since=%d names=%v members=%v err=%v", since, activeNames, members, err)
	}

	if _, _, _, err = divergentValidatorStatus(nodes, vaults, "a-frog", "pk-frog", names); err == nil || !strings.Contains(err.Error(), "is not active") {
		t.Fatalf("a standby divergent validator must fail, got %v", err)
	}
	if _, _, _, err = divergentValidatorStatus(nodes, vaults[:2], "a-cat", "pk-cat", names); err == nil || !strings.Contains(err.Error(), "not a member of an active Asgard") {
		t.Fatalf("a divergent validator outside the active vault must fail, got %v", err)
	}
	few := testNodes(map[string]string{"a-dog": active, "a-cat": active, "a-fox": active})
	if _, _, _, err = divergentValidatorStatus(few, vaults, "a-cat", "pk-cat", names); err == nil || !strings.Contains(err.Error(), "at least four") {
		t.Fatalf("three active validators must fail, got %v", err)
	}
}

// The churn stage left cat standby in the first CI run (three new nodes per
// churn, cat's address sorts last), so the stage waits for the next churn and
// tells a readiness failure apart from slow churning.
func TestEvaluateDivergentActivation(t *testing.T) {
	active := thortypes.NodeStatus_Active.String()
	ready := thortypes.NodeStatus_Ready.String()
	standby := thortypes.NodeStatus_Standby.String()
	node := func(status, preflight, reason string) *openapi.Node {
		return &openapi.Node{Status: status, PreflightStatus: openapi.NodePreflightStatus{Status: preflight, Reason: reason, Code: 1}}
	}

	if _, err := evaluateDivergentActivation(nil, false, 0, false); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("missing node: %v", err)
	}
	if done, err := evaluateDivergentActivation(node(active, active, ""), false, 0, false); !done || err != nil {
		t.Fatalf("active and settled: done=%v err=%v", done, err)
	}
	if done, err := evaluateDivergentActivation(node(active, active, ""), true, 0, false); done || err != nil {
		t.Fatalf("active but still migrating must wait: done=%v err=%v", done, err)
	}
	if done, err := evaluateDivergentActivation(node(ready, ready, ""), false, 0, false); done || err != nil {
		t.Fatalf("ready standby must wait for the next churn: done=%v err=%v", done, err)
	}
	if _, err := evaluateDivergentActivation(node(standby, ready, ""), false, 1, false); err == nil || !strings.Contains(err.Error(), "churning is halted") {
		t.Fatalf("halted churning must fail at once: %v", err)
	}

	_, err := evaluateDivergentActivation(node(standby, standby, "node has not observed BTC within the last 10 blocks"), false, 0, true)
	if err == nil || !strings.Contains(err.Error(), "never became eligible") ||
		!strings.Contains(err.Error(), "not observed BTC") || !strings.Contains(err.Error(), "divergence finding") {
		t.Fatalf("an ineligible divergent validator must be reported as a finding: %v", err)
	}
	_, err = evaluateDivergentActivation(node(standby, ready, ""), false, 0, true)
	if err == nil || strings.Contains(err.Error(), "divergence finding") || !strings.Contains(err.Error(), "did not finish churning in") {
		t.Fatalf("a ready validator that was not churned in is not a finding: %v", err)
	}
	_, err = evaluateDivergentActivation(node(active, active, ""), true, 0, true)
	if err == nil || !strings.Contains(err.Error(), "vaults migrating: true") {
		t.Fatalf("a churn that never finishes must fail: %v", err)
	}
}

func TestPendingDivergentOutbounds(t *testing.T) {
	queue := []openapi.TxOutItem{
		{Chain: "BTC", InHash: openapi.PtrString("IN1"), Height: openapi.PtrInt64(10)},
		{Chain: "ETH", InHash: openapi.PtrString("IN2")},
		{Chain: "base", InHash: openapi.PtrString("IN3")},
	}
	got := pendingDivergentOutbounds(queue)
	if strings.Join(got, ",") != "BTC:IN1@10,base:IN3@0" {
		t.Fatalf("got %v", got)
	}
	if got = pendingDivergentOutbounds(nil); len(got) != 0 {
		t.Fatalf("empty queue: got %v", got)
	}
}

func solvencyVoter(id string, pubKey string, height, consensus int64, signers ...string) thortypes.SolvencyVoter {
	return thortypes.SolvencyVoter{
		Id:                   common.TxID(id),
		Chain:                common.BTCChain,
		PubKey:               common.PubKey(pubKey),
		Height:               height,
		ConsensusBlockHeight: consensus,
		Signers:              signers,
	}
}

func allVaults(string) bool { return true }

// Bifrost reports only insolvent vaults, so a healthy run has no voters for the
// divergent validator's vaults (the second CI run: consensus=0, signed={}). That
// must pass, not wait for reports that never come.
func TestSolvencyAgreementHealthyVaultsHaveNoVoters(t *testing.T) {
	active := map[string]string{"dog": "dog", "cat": "cat", "fox": "fox", "pig": "pig", "frog": "frog"}
	got := summarizeSolvencyAgreement(nil, 100, active, allVaults)
	if got.consensus != 0 || len(got.lone) != 0 || got.splits != 0 {
		t.Fatalf("got %+v", got)
	}
	if err := evaluateSolvencyAgreement(common.BTCChain, got, "cat", active); err != nil {
		t.Fatalf("no reports is agreement: %v", err)
	}
}

func TestSolvencyAgreement(t *testing.T) {
	active := map[string]string{"dog": "dog", "cat": "cat", "fox": "fox", "pig": "pig", "frog": "frog"}
	peers := []string{"dog", "fox", "pig", "frog"}

	// A network-agreed insolvency (e.g. mid-migration) that cat also saw, one
	// before the window, and a lone report from a peer racing a block.
	voters := []thortypes.SolvencyVoter{
		solvencyVoter("old", "vault", 1, 5, peers...),
		solvencyVoter("agreed", "vault", 100, 150, append([]string{"cat"}, peers...)...),
		solvencyVoter("race", "vault", 101, 0, "fox"),
	}
	healthy := summarizeSolvencyAgreement(voters, 100, active, allVaults)
	if healthy.consensus != 1 || healthy.signed["cat"] != 1 || healthy.lone["fox"] != 1 || healthy.lone["cat"] != 0 || healthy.splits != 0 {
		t.Fatalf("healthy: got %+v", healthy)
	}
	if err := evaluateSolvencyAgreement(common.BTCChain, healthy, "cat", active); err != nil {
		t.Fatalf("healthy agreement must pass: %v", err)
	}

	// Cat reads a different balance and reports the vault insolvent every
	// round; nobody confirms it.
	diverged := append([]thortypes.SolvencyVoter{}, voters...)
	for h := int64(110); h < 120; h++ {
		diverged = append(diverged, solvencyVoter(fmt.Sprintf("cat-%d", h), "vault", h, 0, "cat"))
	}
	// One round where the peers also saw an insolvency, with a different coin set.
	diverged = append(diverged, solvencyVoter("peers-120", "vault", 120, 200, peers...), solvencyVoter("cat-120", "vault", 120, 0, "cat"))
	got := summarizeSolvencyAgreement(diverged, 100, active, allVaults)
	if got.lone["cat"] != 11 || got.splits != 1 || got.consensus != 2 {
		t.Fatalf("diverged: got %+v", got)
	}
	err := evaluateSolvencyAgreement(common.BTCChain, got, "cat", active)
	if err == nil || !strings.Contains(err.Error(), "attested 11 insolvency reports") ||
		!strings.Contains(err.Error(), "peers at most 1") || !strings.Contains(err.Error(), "local view") {
		t.Fatalf("divergence must fail and name it, got %v", err)
	}

	// A couple of lone reports beyond the noisiest peer are tolerated.
	tolerated := healthy
	tolerated.lone = map[string]int{"fox": 1, "cat": 1 + divergenceMaxExtraLoneSolvencyReports}
	if err = evaluateSolvencyAgreement(common.BTCChain, tolerated, "cat", active); err != nil {
		t.Fatalf("racing reports must pass: %v", err)
	}
	tolerated.lone["cat"]++
	if err = evaluateSolvencyAgreement(common.BTCChain, tolerated, "cat", active); err == nil {
		t.Fatal("one past the tolerance must fail")
	}
}

// Solvency consensus needs only a third of the active validators
// (SolvencyVoter.HasConsensus uses HasMinority): with five, cat plus one matching
// peer sets ConsensusBlockHeight. That report is confirmed, not lone; only a
// report nobody matched stays at ConsensusBlockHeight 0.
func TestSolvencyAgreementMinorityConsensusIsConfirmed(t *testing.T) {
	active := map[string]string{"dog": "dog", "cat": "cat", "fox": "fox", "pig": "pig", "frog": "frog"}
	var voters []thortypes.SolvencyVoter
	for h := int64(100); h < 110; h++ {
		voters = append(voters, solvencyVoter(fmt.Sprintf("pair-%d", h), "vault", h, h+1, "cat", "fox"))
	}
	got := summarizeSolvencyAgreement(voters, 100, active, allVaults)
	if got.lone["cat"] != 0 || got.consensus != 10 || got.signed["cat"] != 10 || got.signed["fox"] != 10 {
		t.Fatalf("got %+v", got)
	}
	if err := evaluateSolvencyAgreement(common.BTCChain, got, "cat", active); err != nil {
		t.Fatalf("peer-confirmed reports must pass: %v", err)
	}
}

// In the first CI run cat's own daemons read zero for the vault that existed
// before its bifrost started (no wallet import), so it attested insolvency for
// that vault. Only the vaults it is a member of are asserted.
func TestSolvencyAgreementCountsOnlySelectedVaults(t *testing.T) {
	active := map[string]string{"dog": "dog", "cat": "cat", "fox": "fox", "pig": "pig"}
	var voters []thortypes.SolvencyVoter
	for h := int64(100); h < 110; h++ {
		voters = append(voters, solvencyVoter(fmt.Sprintf("old-%d", h), "retiring", h, 0, "cat"))
	}
	member := func(vault string) bool { return vault == "member" }
	got := summarizeSolvencyAgreement(voters, 100, active, member)
	if got.lone["cat"] != 0 {
		t.Fatalf("member vault: got %+v", got)
	}
	if err := evaluateSolvencyAgreement(common.BTCChain, got, "cat", active); err != nil {
		t.Fatalf("member vault agreement must pass: %v", err)
	}
	others := summarizeSolvencyAgreement(voters, 100, active, func(v string) bool { return !member(v) })
	if others.lone["cat"] != 10 {
		t.Fatalf("non-member vault: got %+v", others)
	}
}

func TestJailedNodes(t *testing.T) {
	nodes := []openapi.Node{
		{NodeAddress: "free"},
		{NodeAddress: "released", Jail: openapi.NodeJail{ReleaseHeight: openapi.PtrInt64(100)}},
		{NodeAddress: "jailed", Jail: openapi.NodeJail{ReleaseHeight: openapi.PtrInt64(101), Reason: openapi.PtrString("failed to perform keysign")}},
	}
	got := jailedNodes(nodes, 100)
	if len(got) != 1 || got[0] != "jailed until 101 (failed to perform keysign)" {
		t.Fatalf("got %v", got)
	}
}

func TestDivergentNodeStage(t *testing.T) {
	tkn := baseToken()
	if !tkn.Chain.Equals(common.BASEChain) || tkn.IsGasAsset() {
		t.Fatalf("baseToken: got %s", tkn)
	}

	// Every pair touches a divergent chain on both sides, so the divergent
	// validator signs each outbound and observes each inbound.
	divergent := map[common.Chain]bool{}
	for _, chain := range divergentChains {
		divergent[chain] = true
	}
	for _, pair := range divergenceSwapPairs() {
		if !divergent[pair[0].Chain] || !divergent[pair[1].Chain] || pair[0].Equals(pair[1]) {
			t.Fatalf("pair %s => %s leaves the divergent chains", pair[0], pair[1])
		}
	}

	root := DivergentNode(rand.New(rand.NewPCG(1, 2)))
	var names []string
	swaps := 0
	root.WalkDepthFirst(func(a *Actor) bool {
		names = append(names, a.Name)
		if strings.HasPrefix(a.Name, "Swap ") {
			swaps++
		}
		return true
	})
	joined := strings.Join(names, ",")
	// Churning is halted once the divergent validator is active and resumed at the end.
	order := []string{
		"DivergentNode-Setup",
		"Mimir(all) HaltChurning=1",
		"DivergentNode-Frozen",
		"DivergentNode-Traffic-1",
		"DivergentNode-Traffic-2",
		"DivergentNode-Verify",
		"Mimir(all) HaltChurning=0",
	}
	last := -1
	for _, want := range order {
		idx := strings.Index(joined, want)
		if idx < 0 {
			t.Fatalf("stage is missing %s: %s", want, joined)
		}
		if idx < last {
			t.Fatalf("%s is out of order: %s", want, joined)
		}
		last = idx
	}
	if swaps != 2*len(divergenceSwapPairs()) {
		t.Fatalf("got %d swap actors", swaps)
	}
}

func TestDivergentValidatorIsAMocknetValidator(t *testing.T) {
	found := false
	for _, name := range acommon.MocknetValidatorNames {
		found = found || name == acommon.DivergentValidator
	}
	if !found || acommon.MocknetValidatorNames[0] == acommon.DivergentValidator {
		t.Fatalf("divergent validator %q must be a cluster validator other than the genesis node", acommon.DivergentValidator)
	}
}

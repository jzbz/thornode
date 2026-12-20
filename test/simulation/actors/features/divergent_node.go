package features

import (
	"fmt"
	rand "math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/rpc"
	"gitlab.com/thorchain/thornode/v3/common"
	openapi "gitlab.com/thorchain/thornode/v3/openapi/gen"
	acommon "gitlab.com/thorchain/thornode/v3/test/simulation/actors/common"
	"gitlab.com/thorchain/thornode/v3/test/simulation/actors/core"
	"gitlab.com/thorchain/thornode/v3/test/simulation/pkg/evm"
	"gitlab.com/thorchain/thornode/v3/test/simulation/pkg/thornode"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"

	. "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

////////////////////////////////////////////////////////////////////////////////////////
// DivergentNode
////////////////////////////////////////////////////////////////////////////////////////

// The divergence stage runs against a cluster started with
// build/docker/docker-compose.divergence.yml (make test-simulation-cluster-divergence),
// which perturbs one validator's bifrost (acommon.DivergentValidator) and leaves
// the other four at the default:
//
//   - its BTC and LTC daemons are its own, peered with the shared ones, with a
//     different -minrelaytxfee (bb5f627fa4 / !5254: the BTC floor once followed
//     the daemon's relay fee, so nodes on different Core lines built different
//     transactions; the own daemon also has its own mempool and UTXO view, !5136);
//   - its BASE token whitelist lacks TKN, so its token-metadata store never learns
//     the token its peers know (!4800: EVM solvency reported the locally
//     discovered tokens, so nodes attested different coin sets).
//
// The stage waits for the divergent validator to churn in (the churn stage adds
// only three of the four standby nodes), halts churning so the vault set stays
// fixed, drives swaps through those chains and then asserts that the network
// still converges: every outbound is signed, the divergent node attests no
// insolvency of its own vaults that its peers do not confirm, and no node is
// jailed. The KeysignFailures watcher, started with this stage, fails the run on
// any agreed keysign failure.

// divergentDaemon mirrors one daemon of docker-compose.divergence.yml.
type divergentDaemon struct {
	chain            common.Chain
	sharedHost       string
	divergentHost    string
	distinctRelayFee bool // the overlay must give the divergent daemon its own relay fee
}

var divergentDaemons = []divergentDaemon{
	// Core 29.1+ default (100 sat/kvB) against the shared 26.2 daemon (1000).
	{chain: common.BTCChain, sharedHost: "127.0.0.1:18443", divergentHost: "127.0.0.1:18453", distinctRelayFee: true},
	// DIVERGENCE_LTC_MINRELAYTXFEE may be set empty to keep the default policy.
	{chain: common.LTCChain, sharedHost: "127.0.0.1:38443", divergentHost: "127.0.0.1:38453"},
}

// divergentChains are the chains whose local view the overlay perturbs.
var divergentChains = []common.Chain{common.BTCChain, common.LTCChain, common.BASEChain}

const (
	// A divergent daemon may trail the shared one by a few blocks while it relays.
	divergentDaemonMaxLag = 10

	// UTXO and EVM bifrosts send a solvency report only for a vault they find
	// insolvent (or an all-clear while the chain is halted), so a healthy vault
	// has no solvency voters at all. A node whose view diverges shows up as
	// insolvency reports nobody else confirms. Allow a couple of those beyond the
	// most any peer sent, for a report racing a block or mempool update.
	divergenceMaxExtraLoneSolvencyReports = 2

	// After the outbounds drain, keep watching solvency reports this long so the
	// divergent node has many report heights to disagree on. Scanning in order,
	// UTXO bifrosts check BTC every second block and LTC every tenth (a check
	// skips the next block, and LTC also needs a multiple of five more than five
	// blocks on; bifrost utxo shouldReportSolvency). The overlay sets BASE to
	// every 10 blocks (30s) on all five bifrosts, since default.yaml's 100 is
	// 5 min at mocknet's 3s blocks.
	divergenceSolvencySoak = 2 * time.Minute

	divergenceVerifyTimeout = 15 * time.Minute

	// The churn stage activates three of the four standby validators
	// (NUMBEROFNEWNODESPERCHURN=3). Ready nodes of equal bond churn in by node
	// address, and cat's address sorts last, so cat joins on the next churn
	// (CHURNINTERVAL is 60 blocks after the churn stage). Wait that long.
	divergenceActivationTimeout = 10 * time.Minute
)

// divergenceState is shared by the setup and verification actors of one stage.
type divergenceState struct {
	divergentAddress   string
	divergentPubKey    string
	activeSince        int64
	activeNames        map[string]string // node address -> mocknet name
	memberVaults       map[string]bool   // active vaults the divergent validator is a member of
	activationDeadline time.Time
	solvencySoakEnd    time.Time
}

// DivergentNode builds the divergence stage.
func DivergentNode(rng *rand.Rand) *Actor {
	state := &divergenceState{}
	a := NewActor("DivergentNode", rng)

	setup := NewActor("DivergentNode-Setup", rng)
	setup.Timeout = divergenceActivationTimeout + 5*time.Minute
	setup.Interval = 5 * time.Second
	setup.Ops = append(setup.Ops,
		func(config *OpConfig) OpResult { return checkDivergentDaemons(setup.Log(), probeUTXODaemon) },
		func(config *OpConfig) OpResult {
			return state.waitDivergentValidatorActive(setup.Log(), config, time.Now)
		},
	)
	a.Append(setup)

	// Freeze the vault set while the stage runs, so a later churn neither
	// rotates the divergent validator out nor migrates funds under the traffic.
	a.Append(NewMultiNodeMimirActor("HaltChurning", 1, rng))
	frozen := NewActor("DivergentNode-Frozen", rng)
	frozen.Timeout = 5 * time.Minute
	frozen.Interval = 5 * time.Second
	frozen.Ops = append(frozen.Ops,
		func(config *OpConfig) OpResult { return waitChurningHalted(frozen.Log()) },
		func(config *OpConfig) OpResult { return state.recordValidators(frozen.Log(), config) },
	)
	a.Append(frozen)

	// Two rounds, each sending concurrent outbounds from the same vault, so a
	// divergent mempool or UTXO view has unconfirmed change to disagree about.
	for round := 1; round <= 2; round++ {
		traffic := NewActor(fmt.Sprintf("DivergentNode-Traffic-%d", round), rng)
		for _, pair := range divergenceSwapPairs() {
			traffic.Children[core.NewSwapActor(pair[0], pair[1], rng)] = true
		}
		a.Append(traffic)
	}

	verify := NewActor("DivergentNode-Verify", rng)
	verify.Timeout = divergenceVerifyTimeout
	verify.Interval = 5 * time.Second
	verify.Ops = append(verify.Ops,
		func(config *OpConfig) OpResult { return waitDivergentOutboundsDrained(verify.Log()) },
		func(config *OpConfig) OpResult { return state.verifySolvencyAgreement(verify.Log(), time.Now) },
		func(config *OpConfig) OpResult { return verifyNoJailedNodes(verify.Log()) },
	)
	a.Append(verify)
	a.Append(NewMultiNodeMimirActor("HaltChurning", 0, rng))

	return a
}

// divergenceSwapPairs crosses the divergent chains so the divergent node signs
// BTC, LTC and BASE.TKN outbounds and observes their inbounds.
func divergenceSwapPairs() [][2]common.Asset {
	tkn := baseToken()
	return [][2]common.Asset{
		{common.BTCAsset, common.LTCAsset},
		{common.LTCAsset, common.BTCAsset},
		{common.BTCAsset, tkn},
		{tkn, common.LTCAsset},
		{common.LTCAsset, tkn},
		{tkn, common.BTCAsset},
		{common.BASEChain.GetGasAsset(), common.BTCAsset},
	}
}

// baseToken is the simulation's BASE ERC20, which the overlay removes from the
// divergent node's whitelist.
func baseToken() common.Asset {
	assets := make([]common.Asset, 0, 1)
	for asset := range evm.Tokens(common.BASEChain) {
		if !asset.IsGasAsset() {
			assets = append(assets, asset)
		}
	}
	sort.Slice(assets, func(i, j int) bool { return assets[i].String() < assets[j].String() })
	if len(assets) == 0 {
		panic("simulation has no BASE token")
	}
	return assets[0]
}

////////////////////////////////////////////////////////////////////////////////////////
// Setup
////////////////////////////////////////////////////////////////////////////////////////

// daemonState is what the stage reads from a UTXO daemon.
type daemonState struct {
	relayFeeSats int64
	connections  int32
	height       int64
}

func probeUTXODaemon(chain common.Chain, host string) (daemonState, error) {
	client, err := rpc.NewClient(host, "thorchain", "password", 1, 10*time.Second, chain, zerolog.Nop())
	if err != nil {
		return daemonState{}, err
	}
	info, err := client.GetNetworkInfo()
	if err != nil {
		return daemonState{}, err
	}
	relay, err := btcutil.NewAmount(info.RelayFee)
	if err != nil {
		return daemonState{}, err
	}
	height, err := client.GetBlockCount()
	if err != nil {
		return daemonState{}, err
	}
	return daemonState{relayFeeSats: int64(relay), connections: info.Connections, height: height}, nil
}

// checkDivergentDaemons verifies the overlay is in effect: without it the stage
// would compare five identical nodes and pass vacuously.
func checkDivergentDaemons(log *zerolog.Logger, probe func(common.Chain, string) (daemonState, error)) OpResult {
	for _, d := range divergentDaemons {
		shared, err := probe(d.chain, d.sharedHost)
		if err != nil {
			log.Warn().Err(err).Stringer("chain", d.chain).Msg("shared daemon not reachable yet")
			return OpResult{}
		}
		divergent, err := probe(d.chain, d.divergentHost)
		if err != nil {
			// The cluster is past bootstrap and churn here, so an unreachable
			// divergent daemon means the overlay is not running.
			return OpResult{Finish: true, Error: fmt.Errorf(
				"%s divergent daemon %s unreachable (start the cluster with make test-simulation-cluster-divergence): %w",
				d.chain, d.divergentHost, err)}
		}
		ready, err := evaluateDaemonDivergence(d, shared, divergent)
		log.Info().Stringer("chain", d.chain).
			Int64("shared_relay_fee_sats", shared.relayFeeSats).Int64("divergent_relay_fee_sats", divergent.relayFeeSats).
			Int64("shared_height", shared.height).Int64("divergent_height", divergent.height).
			Int32("divergent_connections", divergent.connections).
			Bool("ready", ready).Msg("divergent daemon")
		if err != nil {
			return OpResult{Finish: true, Error: err}
		}
		if !ready {
			return OpResult{}
		}
	}
	return OpResult{Continue: true}
}

func evaluateDaemonDivergence(d divergentDaemon, shared, divergent daemonState) (bool, error) {
	if d.distinctRelayFee && shared.relayFeeSats == divergent.relayFeeSats {
		return false, fmt.Errorf("%s divergent daemon has the shared relay fee %d sats/kvB; the overlay's -minrelaytxfee is not applied",
			d.chain, divergent.relayFeeSats)
	}
	if divergent.connections < 1 {
		return false, nil
	}
	return divergent.height+divergentDaemonMaxLag >= shared.height, nil
}

// resolveDivergentValidator derives the divergent validator's address and pubkey
// from its simulation user.
func (s *divergenceState) resolveDivergentValidator(config *OpConfig) error {
	if s.divergentAddress != "" {
		return nil
	}
	idx := -1
	for i, name := range acommon.MocknetValidatorNames {
		if name == acommon.DivergentValidator {
			idx = i
		}
	}
	if config == nil || idx < 0 || idx >= len(config.NodeUsers) || config.NodeUsers[idx] == nil {
		return fmt.Errorf("no simulation user for validator %s", acommon.DivergentValidator)
	}
	user := config.NodeUsers[idx]
	address, err := user.PubKey(common.THORChain).GetThorAddress()
	if err != nil {
		return fmt.Errorf("derive %s address: %w", acommon.DivergentValidator, err)
	}
	s.divergentAddress = address.String()
	s.divergentPubKey = user.PubKey(common.THORChain).String()
	return nil
}

// waitDivergentValidatorActive waits for the divergent validator to churn in and
// the churn to finish. If it never becomes eligible, the error says why, from
// THORNode's preflight check: its bifrost is the perturbed one, so that is a
// divergence finding rather than a harness ordering problem.
func (s *divergenceState) waitDivergentValidatorActive(log *zerolog.Logger, config *OpConfig, now func() time.Time) OpResult {
	if err := s.resolveDivergentValidator(config); err != nil {
		return OpResult{Finish: true, Error: err}
	}
	if s.activationDeadline.IsZero() {
		s.activationDeadline = now().Add(divergenceActivationTimeout)
	}
	nodes, err := thornode.GetNodes()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get nodes")
		return OpResult{}
	}
	network, err := thornode.GetNetwork()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get network")
		return OpResult{}
	}
	mimirs, err := thornode.GetMimirs()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get mimirs")
		return OpResult{}
	}
	var node *openapi.Node
	for i := range nodes {
		if nodes[i].NodeAddress == s.divergentAddress {
			node = &nodes[i]
		}
	}
	done, err := evaluateDivergentActivation(node, network.VaultsMigrating, mimirs["HALTCHURNING"], !now().Before(s.activationDeadline))
	if err != nil {
		return OpResult{Finish: true, Error: err}
	}
	if !done {
		event := log.Info().Str("validator", acommon.DivergentValidator).Bool("vaults_migrating", network.VaultsMigrating)
		if node != nil {
			event = event.Str("status", node.Status).Str("preflight", node.PreflightStatus.Status).Str("preflight_reason", node.PreflightStatus.Reason)
		}
		event.Msg("waiting for the divergent validator to churn in")
		return OpResult{}
	}
	return OpResult{Continue: true}
}

func evaluateDivergentActivation(node *openapi.Node, migrating bool, haltChurning int64, expired bool) (bool, error) {
	name := acommon.DivergentValidator
	if node == nil {
		return false, fmt.Errorf("validator %s is not registered on THORNode", name)
	}
	active := node.Status == thortypes.NodeStatus_Active.String()
	if active && !migrating {
		return true, nil
	}
	if !active && haltChurning > 0 {
		return false, fmt.Errorf("validator %s is %s and churning is halted (HALTCHURNING=%d), so it cannot churn in; run the churn stage before divergence",
			name, node.Status, haltChurning)
	}
	if !expired {
		return false, nil
	}
	if !active && node.PreflightStatus.Status != thortypes.NodeStatus_Ready.String() {
		return false, fmt.Errorf("validator %s never became eligible to churn in within %s: status %s, preflight %s (code %d): %s. "+
			"Its bifrost is the perturbed one (own BTC/LTC daemons, BASE whitelist without TKN), so this is a divergence finding: inspect bifrost-%s's log",
			name, divergenceActivationTimeout, node.Status, node.PreflightStatus.Status, node.PreflightStatus.Code, node.PreflightStatus.Reason, name)
	}
	return false, fmt.Errorf("validator %s was %s (preflight %s) but did not finish churning in within %s (vaults migrating: %v)",
		name, node.Status, node.PreflightStatus.Status, divergenceActivationTimeout, migrating)
}

// waitChurningHalted waits for the HaltChurning vote and for no vault to be
// migrating, so the vault set is fixed for the rest of the stage.
func waitChurningHalted(log *zerolog.Logger) OpResult {
	mimirs, err := thornode.GetMimirs()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get mimirs")
		return OpResult{}
	}
	network, err := thornode.GetNetwork()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get network")
		return OpResult{}
	}
	if mimirs["HALTCHURNING"] < 1 || network.VaultsMigrating {
		log.Info().Int64("halt_churning", mimirs["HALTCHURNING"]).Bool("vaults_migrating", network.VaultsMigrating).
			Msg("waiting for churning to halt")
		return OpResult{}
	}
	return OpResult{Continue: true}
}

// recordValidators requires the divergent validator to be active and a member of
// an active Asgard vault, so it really takes part in signing and attesting.
func (s *divergenceState) recordValidators(log *zerolog.Logger, config *OpConfig) OpResult {
	if err := s.resolveDivergentValidator(config); err != nil {
		return OpResult{Finish: true, Error: err}
	}

	nodes, err := thornode.GetNodes()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get nodes")
		return OpResult{}
	}
	vaults, err := thornode.GetVaults()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get vaults")
		return OpResult{}
	}
	names := make(map[string]string, len(config.NodeUsers))
	for i, u := range config.NodeUsers {
		if u == nil || i >= len(acommon.MocknetValidatorNames) {
			continue
		}
		if addr, addrErr := u.PubKey(common.THORChain).GetThorAddress(); addrErr == nil {
			names[addr.String()] = acommon.MocknetValidatorNames[i]
		}
	}
	activeSince, activeNames, memberVaults, err := divergentValidatorStatus(nodes, vaults, s.divergentAddress, s.divergentPubKey, names)
	if err != nil {
		return OpResult{Finish: true, Error: err}
	}
	s.activeSince, s.activeNames, s.memberVaults = activeSince, activeNames, memberVaults
	log.Info().Str("validator", acommon.DivergentValidator).Str("address", s.divergentAddress).
		Int64("active_since", activeSince).Int("active_validators", len(activeNames)).Int("member_vaults", len(memberVaults)).
		Msg("divergent validator is an active vault member")
	return OpResult{Continue: true}
}

func divergentValidatorStatus(nodes []openapi.Node, vaults []openapi.Vault, address, pubKey string, names map[string]string) (int64, map[string]string, map[string]bool, error) {
	var activeSince int64 = -1
	active := make(map[string]string)
	for _, node := range nodes {
		if node.Status != thortypes.NodeStatus_Active.String() {
			continue
		}
		name := names[node.NodeAddress]
		if name == "" {
			name = node.NodeAddress
		}
		active[node.NodeAddress] = name
		if node.NodeAddress == address {
			activeSince = node.ActiveBlockHeight
		}
	}
	if activeSince < 0 {
		return 0, nil, nil, fmt.Errorf("validator %s (%s) is not active", acommon.DivergentValidator, address)
	}
	if len(active) < 4 {
		return 0, nil, nil, fmt.Errorf("divergence needs at least four active validators so the divergent one is a minority, got %d", len(active))
	}
	members := make(map[string]bool)
	for _, vault := range vaults {
		if vault.Status != thortypes.VaultStatus_ActiveVault.String() || vault.PubKey == nil {
			continue
		}
		for _, member := range vault.Membership {
			if member == pubKey {
				members[*vault.PubKey] = true
			}
		}
	}
	if len(members) == 0 {
		return 0, nil, nil, fmt.Errorf("validator %s is not a member of an active Asgard vault", acommon.DivergentValidator)
	}
	return activeSince, active, members, nil
}

////////////////////////////////////////////////////////////////////////////////////////
// Verify
////////////////////////////////////////////////////////////////////////////////////////

func waitDivergentOutboundsDrained(log *zerolog.Logger) OpResult {
	var queue []openapi.TxOutItem
	if err := thornode.Get(thornode.BaseURL()+"/thorchain/queue/outbound", &queue); err != nil {
		log.Warn().Err(err).Msg("failed to get outbound queue")
		return OpResult{}
	}
	if pending := pendingDivergentOutbounds(queue); len(pending) > 0 {
		log.Info().Strs("pending", pending).Msg("waiting for outbounds on divergent chains to be signed")
		return OpResult{}
	}
	return OpResult{Continue: true}
}

func pendingDivergentOutbounds(queue []openapi.TxOutItem) []string {
	var pending []string
	for _, item := range queue {
		for _, chain := range divergentChains {
			if strings.EqualFold(item.Chain, chain.String()) {
				pending = append(pending, fmt.Sprintf("%s:%s@%d", item.Chain, item.GetInHash(), item.GetHeight()))
			}
		}
	}
	return pending
}

// solvencyAgreement summarises the solvency voters of one chain. Bifrost reports
// a vault only when it finds it insolvent, so a healthy vault has no voters.
type solvencyAgreement struct {
	// consensus counts the insolvency reports the network agreed on since a
	// height, and signed who signed them.
	consensus int
	signed    map[string]int
	// lone counts, per signer, the reports that never reached consensus: an
	// insolvency too few active validators saw. Solvency consensus needs a third
	// of them (SolvencyVoter.HasConsensus uses HasMinority), so with five
	// validators that is a report no peer matched.
	lone map[string]int
	// splits are (vault, height) rounds with more than one reported coin set.
	splits int
}

// summarizeSolvencyAgreement counts the voters of the vaults include accepts.
// since bounds the consensus voters; lone voters carry no THORNode height, so
// callers pass vaults that did not exist before the window.
func summarizeSolvencyAgreement(voters []thortypes.SolvencyVoter, since int64, active map[string]string, include func(vault string) bool) solvencyAgreement {
	agreement := solvencyAgreement{signed: make(map[string]int), lone: make(map[string]int)}
	type round struct {
		pubKey common.PubKey
		height int64
	}
	ids := make(map[round]int)
	for _, voter := range voters {
		if !include(voter.PubKey.String()) {
			continue
		}
		ids[round{voter.PubKey, voter.Height}]++
		if voter.ConsensusBlockHeight == 0 {
			for _, signer := range voter.Signers {
				agreement.lone[signer]++
			}
			continue
		}
		if voter.ConsensusBlockHeight < since {
			continue
		}
		agreement.consensus++
		for _, signer := range voter.Signers {
			if _, ok := active[signer]; ok {
				agreement.signed[signer]++
			}
		}
	}
	for _, n := range ids {
		if n > 1 {
			agreement.splits++
		}
	}
	return agreement
}

// evaluateSolvencyAgreement fails when the divergent validator attested
// insolvencies its peers did not confirm, beyond the most any peer did.
func evaluateSolvencyAgreement(chain common.Chain, agreement solvencyAgreement, divergent string, active map[string]string) error {
	peerMax := 0
	for address := range active {
		if address != divergent && agreement.lone[address] > peerMax {
			peerMax = agreement.lone[address]
		}
	}
	if lone := agreement.lone[divergent]; lone > peerMax+divergenceMaxExtraLoneSolvencyReports {
		return fmt.Errorf("%s: divergent validator %s attested %d insolvency reports for its own vaults that never reached consensus (a third of active validators; peers at most %d, %d split rounds): its local view of the vault balance differs from its peers'",
			chain, active[divergent], lone, peerMax, agreement.splits)
	}
	return nil
}

func (s *divergenceState) verifySolvencyAgreement(log *zerolog.Logger, now func() time.Time) OpResult {
	if s.solvencySoakEnd.IsZero() {
		s.solvencySoakEnd = now().Add(divergenceSolvencySoak)
	}
	for _, chain := range divergentChains {
		voters, err := thornode.GetSolvencyVoters(chain)
		if err != nil {
			log.Warn().Err(err).Stringer("chain", chain).Msg("failed to read solvency voters")
			return OpResult{}
		}
		// Only the vaults the divergent validator signs for are asserted; they
		// were created when it churned in, so all their voters are in the window.
		// bifrost imports a UTXO vault address into its daemon wallet only for
		// vaults it learns after its chain clients start, so with its own daemon
		// it reads a zero balance for older vaults. Reports on those are logged.
		member := func(vault string) bool { return s.memberVaults[vault] }
		agreement := summarizeSolvencyAgreement(voters, s.activeSince, s.activeNames, member)
		others := summarizeSolvencyAgreement(voters, s.activeSince, s.activeNames, func(vault string) bool { return !member(vault) })
		log.Info().Stringer("chain", chain).
			Int("consensus_insolvencies", agreement.consensus).Interface("signed", s.byName(agreement.signed)).
			Interface("lone_reports", s.byName(agreement.lone)).Int("split_rounds", agreement.splits).
			Int("non_member_consensus_insolvencies", others.consensus).
			Interface("non_member_lone_reports", s.byName(others.lone)).
			Msg("solvency agreement")
		if others.lone[s.divergentAddress] > 0 {
			log.Warn().Stringer("chain", chain).Int("reports", others.lone[s.divergentAddress]).
				Msg("divergent validator attested an unconfirmed insolvency for a vault it is not a member of")
		}
		if err = evaluateSolvencyAgreement(chain, agreement, s.divergentAddress, s.activeNames); err != nil {
			return OpResult{Finish: true, Error: err}
		}
	}
	if now().Before(s.solvencySoakEnd) {
		return OpResult{}
	}
	return OpResult{Continue: true}
}

// byName keys per-validator counts by mocknet name for logging.
func (s *divergenceState) byName(counts map[string]int) map[string]int {
	out := make(map[string]int, len(counts))
	for address, n := range counts {
		name := s.activeNames[address]
		if name == "" {
			name = address
		}
		out[name] = n
	}
	return out
}

func verifyNoJailedNodes(log *zerolog.Logger) OpResult {
	block, err := thornode.GetBlock(0)
	if err != nil {
		log.Warn().Err(err).Msg("failed to get block")
		return OpResult{}
	}
	nodes, err := thornode.GetNodes()
	if err != nil {
		log.Warn().Err(err).Msg("failed to get nodes")
		return OpResult{}
	}
	if jailed := jailedNodes(nodes, block.Header.Height); len(jailed) > 0 {
		return OpResult{Finish: true, Error: fmt.Errorf("validators jailed at height %d: %s", block.Header.Height, strings.Join(jailed, "; "))}
	}
	return OpResult{Continue: true}
}

func jailedNodes(nodes []openapi.Node, height int64) []string {
	var jailed []string
	for _, node := range nodes {
		release, ok := node.Jail.GetReleaseHeightOk()
		if !ok || release == nil || *release <= height {
			continue
		}
		jailed = append(jailed, fmt.Sprintf("%s until %d (%s)", node.NodeAddress, *release, node.Jail.GetReason()))
	}
	return jailed
}

package utxo

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/wire"
	"github.com/syndtr/goleveldb/leveldb"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	sharedutxo "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/utxo"
	utxorpcc "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/zcash"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	btctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/txscript"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"

	. "gopkg.in/check.v1"

	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type zecConsolidationBridge struct {
	*zecExpiryBridge
	latestHeight int64
	latestErr    error
	observedAt   func(int64) (int64, error)
}

func (b *zecConsolidationBridge) GetBlockHeight() (int64, error) {
	return b.latestHeight, b.latestErr
}

func (b *zecConsolidationBridge) GetLastObservedInHeightAtHeight(chain common.Chain, height int64) (int64, error) {
	b.requestedHeights = append(b.requestedHeights, height)
	return b.observedAt(height)
}

func consolidationObservedAt(height int64) (int64, error) {
	switch {
	case height < 1200:
		return 3499990, nil
	case height < 1238:
		return 3500000, nil
	default:
		return 3500010, nil
	}
}

func (s *ZcashSignerSuite) TestZECConsolidationAcrossTHORChainHeightUpdate(c *C) {
	other := &ZcashSignerSuite{keys: s.keys}
	other.SetUpTest(c)
	defer other.TearDownTest(c)
	first := s.newZecExpiryFixture(c)
	defer first.rpcServer.Close()
	second := other.newZecExpiryFixture(c)
	defer second.rpcServer.Close()
	first.localHeight.Store(3500011)
	second.localHeight.Store(3500012)
	s.client.bridge = &zecConsolidationBridge{first.bridge, 1237, nil, consolidationObservedAt}
	secondBridge := &zecConsolidationBridge{second.bridge, 1238, nil, consolidationObservedAt}
	other.client.bridge = secondBridge
	vault := types.Vault{PubKey: first.tx.VaultPubKey, BlockHeight: 1100}

	// Both scanners process the same ZEC block, but latest THORChain queries
	// straddle a LastChainHeight update. Compare the actual digest and policy
	// height handed to TSS through the real consolidation entry point.
	for _, client := range []*Client{s.client, other.client} {
		err := client.consolidateVaultUTXOs(vault, 1, 3500010)
		c.Assert(err, ErrorMatches, "(?s)sign consolidate txout item: .*injected signing failure.*")
	}
	c.Assert(first.signer.heights, DeepEquals, []int64{1200})
	c.Assert(second.signer.heights, DeepEquals, first.signer.heights)
	c.Assert(first.signer.digests, HasLen, 1)
	c.Assert(second.signer.digests, DeepEquals, first.signer.digests)

	// Retrying this same scanned round after another update keeps its anchor.
	secondBridge.latestHeight = 1250
	err := other.client.consolidateVaultUTXOs(vault, 1, 3500010)
	c.Assert(err, ErrorMatches, "(?s).*injected signing failure.*")
	c.Assert(second.signer.heights[1], Equals, int64(1200))
	c.Assert(second.signer.digests[1], DeepEquals, first.signer.digests[0])

	// A slow scanner may still invoke the same round after its fixed expiry.
	// It must fail before TSS instead of deriving a fresh expiry from latest.
	second.localHeight.Store(3500040)
	err = other.client.consolidateVaultUTXOs(vault, 1, 3500010)
	c.Assert(errors.Is(err, chainclienttypes.ErrTxExpired), Equals, true)
	c.Assert(second.signer.digests, HasLen, 2)
}

func (s *ZcashSignerSuite) TestZECConsolidationHeightResolution(c *C) {
	bridge := &zecConsolidationBridge{
		zecExpiryBridge: &zecExpiryBridge{ThorchainBridge: s.bridge},
		observedAt:      consolidationObservedAt,
	}
	s.client.bridge = bridge
	for _, tc := range []struct {
		scanned, latest, vault, expected int64
	}{
		{3500010, 1200, 1100, 1200},          // Crossing is the latest visible block.
		{3500019, 1238, 1100, 1200},          // One round spans a native reporting interval.
		{3500020, 1250, 1100, 1238},          // Next round selects the next agreed crossing.
		{3500010, 1250, 1210, 1210},          // Never evaluate policy before vault creation.
		{3500010, 1210, 1210, 1210},          // Newly created vault, no search needed.
		{3500010, math.MaxInt64, 1100, 1200}, // Lookback cannot overflow.
	} {
		height, err := s.client.getZecConsolidationHeight(tc.scanned, tc.latest, tc.vault)
		c.Assert(err, IsNil, Commentf("%+v", tc))
		c.Assert(height, Equals, tc.expected, Commentf("%+v", tc))
	}
}

func (s *ZcashSignerSuite) TestZECConsolidationDefersWithoutSharedHeight(c *C) {
	fixture := s.newZecExpiryFixture(c)
	defer fixture.rpcServer.Close()
	vault := types.Vault{PubKey: fixture.tx.VaultPubKey, BlockHeight: 1100}
	for _, tc := range []struct {
		latest       int64
		latestErr    error
		observedAt   func(int64) (int64, error)
		errorPattern string
	}{
		{1199, nil, consolidationObservedAt, ".*not yet agreed.*"},
		{0, nil, consolidationObservedAt, ".*invalid consolidation heights.*"},
		{1238, errors.New("THORChain unavailable"), consolidationObservedAt, ".*THORChain unavailable"},
		{1238, nil, func(height int64) (int64, error) {
			if height < 1238 {
				return 0, errors.New("historical state pruned")
			}
			return consolidationObservedAt(height)
		}, ".*historical state pruned"},
	} {
		s.client.bridge = &zecConsolidationBridge{fixture.bridge, tc.latest, tc.latestErr, tc.observedAt}
		err := s.client.consolidateVaultUTXOs(vault, 1, 3500010)
		c.Assert(err, ErrorMatches, tc.errorPattern)
		c.Assert(fixture.signer.digests, HasLen, 0)
	}
}

// zecConsolidationLedger is a confirmed-UTXO RPC backend, not THORNode accounting
// or a distributed TSS ceremony. It checks input ownership, signatures and ZIP-317
// fees before accepting a broadcast. Tests explicitly confirm each accepted tx.
type zecConsolidationLedger struct {
	server       *httptest.Server
	mu           sync.Mutex
	inputs       []zecInputSelectionCandidate
	transactions []*zcash.Tx
	confirmed    int
	fees         []uint64
	source       []byte
	address      string
	fixture      *zecExpiryFixture
}

func (l *zecConsolidationLedger) accept(raw string) (string, error) {
	payload, err := hex.DecodeString(raw)
	if err != nil {
		return "", err
	}
	tx, err := zcash.ParseTx(payload)
	if err != nil {
		return "", err
	}
	id, err := tx.ID()
	if err != nil {
		return "", err
	}
	previous := make([]*wire.TxOut, len(tx.TxIn))
	spent := make(map[string]bool, len(tx.TxIn))
	var inputTotal, outputTotal uint64
	inputBytes, outputBytes := 0, 0
	for i, in := range tx.TxIn {
		key := formatUtxoKey(in.PreviousOutPoint.Hash.String(), in.PreviousOutPoint.Index)
		if spent[key] {
			return "", fmt.Errorf("duplicate input: %s", key)
		}
		spent[key] = true
		for _, u := range l.inputs {
			if formatUtxoKey(u.TxID, u.Index) == key {
				inputTotal += u.Satoshis
				previous[i] = wire.NewTxOut(int64(u.Satoshis), l.source)
				break
			}
		}
		if previous[i] == nil {
			return "", fmt.Errorf("missing input: %s", key)
		}
		inputBytes += in.SerializeSize()
	}
	hashes, err := zcash.NewSigHashes(tx, previous)
	if err != nil {
		return "", err
	}
	for i, in := range tx.TxIn {
		pushes, pushErr := btctxscript.PushedData(in.SignatureScript)
		if pushErr != nil || len(pushes) != 2 || len(pushes[0]) < 2 {
			return "", errors.New("invalid signature script")
		}
		sig, sigErr := btcec.ParseDERSignature(pushes[0][:len(pushes[0])-1], btcec.S256())
		if sigErr != nil {
			return "", sigErr
		}
		pub, pubErr := btcec.ParsePubKey(pushes[1], btcec.S256())
		if pubErr != nil {
			return "", pubErr
		}
		digest, hashErr := hashes.SignatureHash(i)
		if hashErr != nil {
			return "", hashErr
		}
		if !bytes.Equal(pub.SerializeCompressed(), l.fixture.signer.privateKey.PubKey().SerializeCompressed()) || !sig.Verify(digest, pub) {
			return "", errors.New("bad signature")
		}
	}
	for _, out := range tx.TxOut {
		if out.Value < 0 {
			return "", errors.New("negative output")
		}
		outputTotal += uint64(out.Value)
		outputBytes += out.SerializeSize()
	}
	conventional := uint64(1000 * max(2, (inputBytes+149)/150, (outputBytes+33)/34))
	if outputTotal > inputTotal || inputTotal-outputTotal < conventional {
		return "", errors.New("ZIP-317 fee shortfall")
	}
	next := make([]zecInputSelectionCandidate, 0, len(l.inputs))
	for _, u := range l.inputs {
		if !spent[formatUtxoKey(u.TxID, u.Index)] {
			next = append(next, u)
		}
	}
	for i, out := range tx.TxOut {
		if out.Value > 0 && bytes.Equal(out.PkScript, l.source) {
			next = append(next, zecInputSelectionCandidate{TxID: id.String(), Index: uint32(i), Address: l.address, Script: hex.EncodeToString(l.source), Satoshis: uint64(out.Value)})
		}
	}
	l.inputs = next
	l.transactions = append(l.transactions, tx)
	l.fees = append(l.fees, inputTotal-outputTotal)
	return id.String(), nil
}

func (s *ZcashSignerSuite) newConsolidationLedger(c *C, f *zecExpiryFixture) *zecConsolidationLedger {
	source, err := s.client.getSourceScript(f.tx)
	c.Assert(err, IsNil)
	addr, err := f.tx.VaultPubKey.GetAddress(common.ZECChain)
	c.Assert(err, IsNil)
	ledger := &zecConsolidationLedger{source: source, address: addr.String(), fixture: f}
	for i := 1; i <= 290; i++ {
		ledger.inputs = append(ledger.inputs, zecInputSelectionCandidate{TxID: fmt.Sprintf("%064x", i), Height: 3499900, Address: addr.String(), Script: hex.EncodeToString(source), Satoshis: 1_000_000})
	}
	target, err := url.Parse(f.rpcServer.URL)
	c.Assert(err, IsNil)
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), 500)
			return
		}
		var req struct {
			Method string
			Params []json.RawMessage
			ID     json.RawMessage
		}
		if decodeErr := json.Unmarshal(body, &req); decodeErr != nil {
			http.Error(w, decodeErr.Error(), 400)
			return
		}
		reply := func(result any, problem error) {
			var rpcErr any
			if problem != nil {
				rpcErr = map[string]any{"code": -1, "message": problem.Error()}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": rpcErr})
		}
		ledger.mu.Lock()
		defer ledger.mu.Unlock()
		switch req.Method {
		case "getaddressutxos":
			reply(ledger.inputs, nil)
		case "getrawtransaction":
			var id string
			if len(req.Params) == 0 || json.Unmarshal(req.Params[0], &id) != nil {
				reply(nil, errors.New("bad lookup"))
				return
			}
			for i, tx := range ledger.transactions {
				hash, hashErr := tx.ID()
				if hashErr != nil {
					reply(nil, hashErr)
					return
				}
				if hash.String() != id {
					continue
				}
				vins := make([]btcjson.Vin, len(tx.TxIn))
				for j, in := range tx.TxIn {
					vins[j] = btcjson.Vin{Txid: in.PreviousOutPoint.Hash.String(), Vout: in.PreviousOutPoint.Index}
				}
				result := &btcjson.TxRawResult{Txid: id, Vin: vins}
				if i < ledger.confirmed {
					result.Confirmations = 1
					result.BlockHash = fmt.Sprintf("%064x", i+1000)
				}
				reply(result, nil)
				return
			}
			reply(nil, errors.New("unknown transaction"))
		case "sendrawtransaction":
			var raw string
			if len(req.Params) == 0 || json.Unmarshal(req.Params[0], &raw) != nil {
				reply(nil, errors.New("bad payload"))
				return
			}
			id, acceptErr := ledger.accept(raw)
			reply(id, acceptErr)
		default:
			r.Body = io.NopCloser(bytes.NewReader(body))
			proxy.ServeHTTP(w, r)
		}
	}))
	ledger.server = server
	s.client.rpc, err = utxorpcc.NewClient(server.Listener.Addr().String(), s.cfg.UserName, s.cfg.Password, 0, time.Second, common.ZECChain, s.client.log)
	c.Assert(err, IsNil)
	return ledger
}

func (l *zecConsolidationLedger) balance() (uint64, int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var balance uint64
	for _, u := range l.inputs {
		balance += u.Satoshis
	}
	return balance, len(l.inputs), len(l.transactions)
}

func (l *zecConsolidationLedger) confirm(c *C, client *Client) uint64 {
	l.mu.Lock()
	c.Assert(len(l.transactions), Equals, l.confirmed+1)
	l.confirmed++
	tx := l.transactions[l.confirmed-1]
	hash, err := tx.ID()
	c.Assert(err, IsNil)
	height := l.fixture.localHeight.Add(1)
	for i := range l.inputs {
		if l.inputs[i].TxID == hash.String() {
			l.inputs[i].Height = height
		}
	}
	fee := l.fees[l.confirmed-1]
	var amount uint64
	for _, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, l.source) {
			amount += uint64(out.Value)
		}
	}
	l.mu.Unlock()
	client.OnObservedTxIn(stypes.TxInItem{Tx: hash.String(), Sender: l.address, To: l.address, Memo: "consolidate", Coins: common.NewCoins(common.NewCoin(common.ZECAsset, cosmos.NewUint(amount))), Gas: common.Gas{common.NewCoin(common.ZECAsset, cosmos.NewUint(fee))}, ObservedVaultPubKey: l.fixture.tx.VaultPubKey}, height)
	blockMeta, err := client.temporalStorage.GetBlockMeta(height)
	c.Assert(err, IsNil)
	c.Assert(blockMeta, NotNil)
	c.Assert(blockMeta.SelfTransactions, DeepEquals, []string{hash.String()})

	return fee
}

// TestZECConsolidationRepeatedBatchesRecoverMigration runs on the cache-only
// branch and on the separately recorded fee/eligibility integration overlay.
// THORNode gas debits and re-scheduling are simulated below; the production
// Bifrost selection, signing, broadcast, observation and persistent cache run.
func (s *ZcashSignerSuite) TestZECConsolidationRepeatedBatchesRecoverMigration(c *C) {
	f := s.newZecExpiryFixture(c)
	defer f.rpcServer.Close()
	f.signer.fail = false
	f.localHeight.Store(3500011)
	s.client.minRelayFeeSats.Store(0)
	// Retain the original 34-holder topology. Peer statuses and the 23-of-34
	// distributed keysign are mocked; the integration overlay uses a Standby
	// local initiator and separately compares all 22 Active / 12 Standby plans.
	membership := make([]string, 34)
	membership[0] = s.client.nodePubKey.String()
	for i := 1; i < len(membership); i++ {
		membership[i] = types.GetRandomPubKey().String()
	}
	vault := types.Vault{PubKey: f.tx.VaultPubKey, BlockHeight: 1100, Status: types.VaultStatus_RetiringVault, Membership: membership}
	observedAt := func(height int64) (int64, error) {
		if height < 1200 {
			return 3499990, nil
		}
		return 3500000 + (height-1200)/50*10, nil
	}
	bridge := &consolidationCacheBridge{zecConsolidationBridge: &zecConsolidationBridge{f.bridge, 1237, nil, observedAt}, vaults: types.Vaults{vault}, status: types.NodeStatus_Active}
	s.client.bridge = bridge
	s.client.cfg.UTXO.MaxUTXOsToSpend = 10
	s.client.cfg.SignerCacheExpiry = time.Hour
	// Use a disk DB so the reconstructed cache below is a real close/reopen.
	c.Assert(s.db.Close(), IsNil)
	dbPath := c.MkDir()
	var err error
	s.db, err = leveldb.OpenFile(dbPath, nil)
	c.Assert(err, IsNil)
	s.client.temporalStorage, err = sharedutxo.NewTemporalStorage(s.db, 0)
	c.Assert(err, IsNil)
	s.client.signerCacheManager, err = signercache.NewSignerCacheManager(s.db)
	c.Assert(err, IsNil)
	ledger := s.newConsolidationLedger(c, f)
	defer ledger.server.Close()
	const initialBalance = uint64(290_000_000)
	observedBalance := initialBalance
	const maxGas = uint64(57_856) // 1.5 x the separately reviewed 38,571-zat report.
	migration := f.tx
	migration.ToAddress, err = types.GetRandomPubKey().GetAddress(common.ZECChain)
	c.Assert(err, IsNil)
	migration.MaxGas = common.Gas{common.NewCoin(common.ZECAsset, cosmos.NewUint(maxGas))}
	rebuildMigration := func() {
		// Model a fresh first-round migration after observed gas debits, not a
		// retry of an unchanged obligation against a shrinking vault.
		migration.Coins = common.NewCoins(common.NewCoin(common.ZECAsset, cosmos.NewUint(observedBalance/5-maxGas)))
	}
	rebuildMigration()
	unsigned, amounts, buildErr := s.client.buildTx(migration, ledger.source, 3500000)
	if buildErr != nil {
		// ZIP-317 fee MR refuses the original 58-input plan before signing.
		c.Assert(buildErr, ErrorMatches, "ZEC fee 57856 after limits is below the ZIP-317 fee 58000 for 58 inputs")
	} else {
		// On the cache-only base the old fee code builds an underpaid plan.
		c.Assert(unsigned.TxIn, HasLen, 58)
		var inputAmount, outputAmount int64
		for _, amount := range amounts {
			inputAmount += amount
		}
		for _, out := range unsigned.TxOut {
			outputAmount += out.Value
		}
		c.Assert(inputAmount-outputAmount, Equals, int64(maxGas))
		c.Assert(inputAmount-outputAmount < int64(58_000), Equals, true)
	}
	var prior *wire.MsgTx
	var totalGas uint64
	for batch := 0; batch < 26; batch++ {
		// Simulate quorum-reported height advancing across native 10-block windows.
		bridge.latestHeight = 1237 + (f.localHeight.Load()-3500010)/10*50
		before := len(f.signer.digests)
		s.client.wg.Add(1)
		s.client.consolidateUTXOs(f.localHeight.Load())
		balance, count, broadcasts := ledger.balance()
		c.Assert(broadcasts, Equals, batch+1, Commentf("batch %d must broadcast after the prior confirmed batch", batch+1))
		c.Assert(len(f.signer.digests)-before, Equals, 10)
		c.Assert(count, Equals, 290-9*(batch+1))
		ledger.mu.Lock()
		current := ledger.transactions[batch].MsgTx
		if prior != nil {
			seen := map[wire.OutPoint]bool{}
			for _, input := range prior.TxIn {
				seen[input.PreviousOutPoint] = true
			}
			for _, input := range current.TxIn {
				c.Assert(seen[input.PreviousOutPoint], Equals, false)
			}
		}
		prior = current
		ledger.mu.Unlock()
		gas := ledger.confirm(c, s.client)
		totalGas += gas
		observedBalance -= gas // Model the observed gas debit to the retiring vault.
		c.Assert(balance, Equals, observedBalance)
		rebuildMigration()
		if batch == 0 {
			// Close/reopen storage and reconstruct the production client/cache.
			old := s.client
			c.Assert(s.db.Close(), IsNil)
			s.db, err = leveldb.OpenFile(dbPath, nil)
			c.Assert(err, IsNil)
			s.client, err = NewClient(s.keys, old.cfg, nil, s.bridge, s.m)
			c.Assert(err, IsNil)
			s.client.rpc = old.rpc
			s.client.bridge = bridge
			s.client.tssKeySigner = f.signer
			s.client.temporalStorage, err = sharedutxo.NewTemporalStorage(s.db, 0)
			c.Assert(err, IsNil)
			s.client.signerCacheManager, err = signercache.NewSignerCacheManager(s.db)
			c.Assert(err, IsNil)
		}
	}
	c.Assert(totalGas > 0, Equals, true)
	c.Assert(observedBalance, Equals, initialBalance-totalGas)
	// The ZEC broadcast decodes its own payload: every receipt must sit under
	// the key SignTx reads for that exact input batch, not the amount key.
	ledger.mu.Lock()
	batches := append([]*zcash.Tx(nil), ledger.transactions...)
	ledger.mu.Unlock()
	c.Assert(batches, HasLen, 26)
	receipt := stypes.TxOutItem{Chain: common.ZECChain, VaultPubKey: vault.PubKey, Memo: "consolidate"}
	for i, tx := range batches {
		c.Assert(s.client.signerCacheManager.HasSigned(utxoSignerCacheHash(receipt, tx.TxIn)), Equals, true,
			Commentf("batch %d receipt must use the actual-input key", i+1))
	}
	c.Assert(s.client.signerCacheManager.HasSigned(utxoSignerCacheHash(receipt, nil)), Equals, false)
	before := len(f.signer.digests)
	raw, _, observed, err := s.client.SignTx(migration, 1237)
	c.Assert(err, IsNil)
	c.Assert(len(raw) > 0, Equals, true)
	c.Assert(len(f.signer.digests) > before, Equals, true)
	c.Assert(observed, NotNil)
	id, err := s.client.BroadcastTx(migration, raw)
	c.Assert(err, IsNil)
	c.Assert(id, Equals, observed.Tx)
	balance, count, broadcasts := ledger.balance()
	c.Assert(broadcasts, Equals, 27)
	c.Assert(count < 56, Equals, true)
	paid := observed.Coins.GetCoin(common.ZECAsset).Amount.Uint64()
	gas := observed.Gas.ToCoins().GetCoin(common.ZECAsset).Amount.Uint64()
	c.Assert(paid+gas, Equals, observedBalance/5)
	c.Assert(balance, Equals, observedBalance-paid-gas)
	c.Assert(s.client.signerCacheManager.HasSigned(migration.CacheHash()), Equals, true)
	c.Logf("confirmed consolidations=26 gas=%d remaining-before-migration=%d migration-inputs=%d paid=%d migration-gas=%d final-balance=%d", totalGas, observedBalance, len(ledger.transactions[26].TxIn), paid, gas, balance)
	// Ordinary outbound suppression still runs before building/reserving inputs.
	raw, _, _, err = s.client.SignTx(migration, 1237)
	c.Assert(err, IsNil)
	c.Assert(raw, IsNil)
	c.Assert(len(f.signer.digests), Equals, before+len(ledger.transactions[26].TxIn))
}

type consolidationCacheBridge struct {
	*zecConsolidationBridge
	vaults types.Vaults
	status types.NodeStatus
}

func (b *consolidationCacheBridge) GetMimir(key string) (int64, error) {
	if key == "MaxUTXOsToSpend" {
		return 10, nil
	}
	return 0, nil
}
func (b *consolidationCacheBridge) FetchNodeStatus() (types.NodeStatus, error) { return b.status, nil }
func (b *consolidationCacheBridge) GetAsgards() (types.Vaults, error)          { return b.vaults, nil }

func (b *consolidationCacheBridge) GetAsgardPubKeys() ([]thorclient.PubKeyContractAddressPair, error) {
	pairs := make([]thorclient.PubKeyContractAddressPair, 0, len(b.vaults))
	for _, vault := range b.vaults {
		pairs = append(pairs, thorclient.PubKeyContractAddressPair{PubKey: vault.PubKey, Algo: common.SigningAlgoSecp256k1})
	}
	return pairs, nil
}

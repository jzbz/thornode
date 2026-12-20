package signer

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/rs/zerolog/log"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/tron"
	tronapi "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/tron/api"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/xrp"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// recoveryStore fails one selected write while keeping the real LevelDB store
// available for a close/reopen boundary.
type recoveryStore struct {
	SignerStorage
	failNext bool
	passN    int // writes allowed through before failNext applies
}

func (s *recoveryStore) Set(item TxOutStoreItem) error {
	if s.failNext && s.passN > 0 {
		s.passN--
		return s.SignerStorage.Set(item)
	}
	if s.failNext {
		s.failNext = false
		return errors.New("injected LevelDB write failure")
	}
	return s.SignerStorage.Set(item)
}

// recoveryChain models a chain which accepts a payload once, but loses the
// acknowledgement of the first RPC call. Repeating identical bytes is safe;
// signing new bytes could make a second economic payment.
type recoveryChain struct {
	MockChainClient
	signs     int
	requests  [][]byte
	payments  map[string]bool
	lostFirst bool
}

// SignTx returns a nonce checkpoint on success, as EVMClient.SignTx does.
func (c *recoveryChain) SignTx(types.TxOutItem, int64) ([]byte, []byte, *types.TxInItem, error) {
	c.signs++
	return []byte(fmt.Sprintf("nonce-and-payload-%d", c.signs)), []byte("nonce-7"), nil, nil
}

func (c *recoveryChain) BroadcastTx(_ types.TxOutItem, payload []byte) (string, error) {
	c.requests = append(c.requests, bytes.Clone(payload))
	c.payments[string(payload)] = true
	if !c.lostFirst {
		c.lostFirst = true
		return "", errors.New("injected lost RPC acknowledgement")
	}
	return "accepted", nil
}

func (s *SignCoverageSuite) TestRecoverySignedPayloadSurvivesAckLossAndRestart(c *C) {
	path := c.MkDir()
	store, err := NewSignerStore(path, config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	item := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.ETHChain, VaultPubKey: vault,
		ToAddress: "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
		Memo:      "OUT:recovery",
	}, 0)
	c.Assert(store.Set(item), IsNil)
	chain := &recoveryChain{payments: make(map[string]bool)}
	bridge := &mockSignBridge{
		blockHeight: 100,
		constants:   map[string]int64{constants.SigningTransactionPeriod.String(): 300},
		mimirs:      map[string]int64{},
	}
	signer := &Signer{
		logger: log.Logger, storage: store, thorchainBridge: bridge,
		constantsProvider: NewConstantsProvider(bridge),
		chains:            map[common.Chain]chainclients.ChainClient{common.ETHChain: chain},
		pubkeyMgr:         pubkeymanager.NewMockPoolAddressValidator(),
		m:                 GetMetricForTest(c), localPubKeyECDSA: vault,
		tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
	}

	// An unpersisted signature must never reach RPC, but the signed result and
	// its checkpoint are written again before another attempt may re-sign.
	fault := &recoveryStore{SignerStorage: store, failNext: true}
	signer.storage = fault
	_, _, err = signer.signAndBroadcast(item)
	c.Assert(err, ErrorMatches, "persist signed tx before broadcast:.*injected LevelDB write failure")
	c.Assert(chain.requests, HasLen, 0)
	stored, err := store.Get(item.Key())
	c.Assert(err, IsNil)
	c.Assert(stored.SignedTx, HasLen, 0)
	fault.failNext = true
	signer.processTransaction(item)
	c.Assert(chain.signs, Equals, 2)
	c.Assert(chain.requests, HasLen, 0)
	stored, err = store.Get(item.Key())
	c.Assert(err, IsNil)
	c.Assert(stored.SignedTx, DeepEquals, []byte("nonce-and-payload-2"))
	c.Assert(stored.Checkpoint, DeepEquals, []byte("nonce-7"))

	// The next pass rebroadcasts the recovered bytes; its ambiguous RPC result
	// leaves them durable.
	signer.storage = store
	_, _, err = signer.signAndBroadcast(stored)
	c.Assert(err, ErrorMatches, "injected lost RPC acknowledgement")
	c.Assert(chain.signs, Equals, 2)
	c.Assert(chain.requests, HasLen, 1)
	c.Assert(chain.requests[0], DeepEquals, []byte("nonce-and-payload-2"))
	c.Assert(chain.payments, HasLen, 1)
	c.Assert(store.Close(), IsNil)
	store, err = NewSignerStore(path, config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer func() { c.Assert(store.Close(), IsNil) }()
	signer.storage = store
	stored, err = store.Get(item.Key())
	c.Assert(err, IsNil)
	c.Assert(stored.SignedTx, DeepEquals, chain.requests[0])
	// Churn the vault before the retry. The real pipeline must finish the
	// pending signed attempt and remove it after the RPC acknowledgement.
	bridge.vault = ttypes.Vault{Status: ttypes.VaultStatus_RetiringVault}
	pipeline, err := newPipeline(1)
	c.Assert(err, IsNil)
	pipeline.SpawnSignings(signer, bridge)
	pipeline.Wait()
	c.Assert(chain.signs, Equals, 2) // only the two attempts whose first write failed
	c.Assert(chain.requests, HasLen, 2)
	c.Assert(chain.requests[1], DeepEquals, chain.requests[0])
	c.Assert(chain.payments, HasLen, 1)
	c.Assert(store.List(), HasLen, 0)
}

func (s *SignCoverageSuite) TestRecoveryGasRefreshWriteFailureStopsBeforeSigning(c *C) {
	store, err := NewSignerStore(c.MkDir(), config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer func() { c.Assert(store.Close(), IsNil) }()
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	coin := common.NewCoin(common.ETHAsset, cosmos.NewUint(1000))
	address := common.Address("0x90f2b1ae50e6018230e90a33f98c7844a0ab635a")
	oldGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10))}
	newGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(20))}
	item := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.ETHChain, VaultPubKey: vault, ToAddress: address,
		Coins: common.Coins{coin}, Memo: "OUT:recovery-gas", Height: 90,
		MaxGas: oldGas, GasRate: 10,
	}, 0)
	c.Assert(store.Set(item), IsNil)
	item, err = store.Get(item.Key())
	c.Assert(err, IsNil)
	bridge := &mockSignBridge{
		blockHeight: 100,
		constants:   map[string]int64{constants.SigningTransactionPeriod.String(): 300},
		keysign: types.TxOut{Height: 90, TxArray: []types.TxArrayItem{{
			Chain: common.ETHChain, VaultPubKey: vault, ToAddress: address,
			Coin: coin, Memo: item.TxOutItem.Memo, MaxGas: newGas, GasRate: 20,
		}}},
	}
	chain := &recoveryChain{payments: make(map[string]bool)}
	signer := &Signer{
		logger: log.Logger, storage: &recoveryStore{SignerStorage: store, failNext: true},
		thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
		chains:    map[common.Chain]chainclients.ChainClient{common.ETHChain: chain},
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(),
		m:         GetMetricForTest(c), localPubKeyECDSA: vault,
	}
	_, _, err = signer.signAndBroadcast(item)
	c.Assert(err, ErrorMatches, "persist refreshed txout gas before signing:.*injected LevelDB write failure")
	c.Assert(chain.signs, Equals, 0)
	c.Assert(chain.requests, HasLen, 0)
	stored, err := store.Get(item.Key())
	c.Assert(err, IsNil)
	c.Assert(stored.TxOutItem.GasRate, Equals, int64(10))
}

func (s *SignCoverageSuite) TestRecoveryUnsavedSignedTxKeepsRefreshedGas(c *C) {
	store, err := NewSignerStore(c.MkDir(), config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer func() { c.Assert(store.Close(), IsNil) }()
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	coin := common.NewCoin(common.ETHAsset, cosmos.NewUint(1000))
	address := common.Address("0x90f2b1ae50e6018230e90a33f98c7844a0ab635a")
	oldGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10))}
	newGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(20))}
	item := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.ETHChain, VaultPubKey: vault, ToAddress: address,
		Coins: common.Coins{coin}, Memo: "OUT:recovery-gas-unsaved", Height: 90,
		MaxGas: oldGas, GasRate: 10,
	}, 0)
	c.Assert(store.Set(item), IsNil)
	item, err = store.Get(item.Key())
	c.Assert(err, IsNil)
	bridge := &mockSignBridge{
		blockHeight: 100,
		constants:   map[string]int64{constants.SigningTransactionPeriod.String(): 300},
		mimirs:      map[string]int64{},
		keysign: types.TxOut{Height: 90, TxArray: []types.TxArrayItem{{
			Chain: common.ETHChain, VaultPubKey: vault, ToAddress: address,
			Coin: coin, Memo: item.TxOutItem.Memo, MaxGas: newGas, GasRate: 20,
		}}},
	}
	chain := &recoveryChain{payments: make(map[string]bool)}
	// The gas-refresh write succeeds, the signed-payload write fails, and the
	// recovery write in processTransaction succeeds.
	signer := &Signer{
		logger: log.Logger, storage: &recoveryStore{SignerStorage: store, failNext: true, passN: 1},
		thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
		chains:    map[common.Chain]chainclients.ChainClient{common.ETHChain: chain},
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(),
		m:         GetMetricForTest(c), localPubKeyECDSA: vault,
		tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
	}
	signer.processTransaction(item)
	c.Assert(chain.signs, Equals, 1)
	c.Assert(chain.requests, HasLen, 0)
	stored, err := store.Get(item.Key())
	c.Assert(err, IsNil)
	c.Assert(stored.SignedTx, DeepEquals, []byte("nonce-and-payload-1"))
	c.Assert(stored.Checkpoint, DeepEquals, []byte("nonce-7"))
	// The persisted description must match the gas the payload was signed with.
	c.Assert(stored.TxOutItem.GasRate, Equals, int64(20))
	c.Assert(stored.TxOutItem.MaxGas, DeepEquals, newGas)
}

// Exercise the real XRP client and signer queue without starting a scanner.
type healthyXRPClient struct{ *xrp.Client }

func (*healthyXRPClient) IsBlockScannerHealthy() bool { return true }

func (s *SignSuite) TestXRPSubmissionRechecksBeforeReschedule(c *C) {
	private, err := s.thorKeys.GetPrivateKey()
	c.Assert(err, IsNil)
	pub, err := cryptocodec.ToCmtPubKeyInterface(private.PubKey())
	c.Assert(err, IsNil)
	nextVault, err := common.NewPubKeyFromCrypto(pub)
	c.Assert(err, IsNil)
	for _, tc := range []struct{ engine, outcome string }{
		{"tefPAST_SEQ", "competing payment"},
		{"tefPAST_SEQ", "tecDST_TAG_NEEDED"},
		{"tefALREADY", "tecUNFUNDED_PAYMENT"},
		{"tecUNFUNDED_PAYMENT", "tecUNFUNDED_PAYMENT"},
		{"telINSUF_FEE_P", "tesSUCCESS"},
		{"terQUEUED", "tesSUCCESS"},
	} {
		sign, bridge, vault := outboundHaltSigner(c, nil)
		bridge.keysignErr = nil
		sender, addrErr := vault.PubKey.GetAddress(common.XRPChain)
		c.Assert(addrErr, IsNil)
		const to = "rQwpQ54X5gJyLGg4QGp3HSkjdf3u37NqiZ"
		blob, encodeErr := binarycodec.Encode(map[string]any{
			"TransactionType": "Payment", "Sequence": uint32(6), "Account": sender.String(), "Destination": to,
			"SigningPubKey": "02" + strings.Repeat("12", 32), "TxnSignature": "3045022100AA",
		})
		c.Assert(encodeErr, IsNil)
		payload, decodeErr := hex.DecodeString(blob)
		c.Assert(decodeErr, IsNil)
		var closed atomic.Bool
		var submitted, history atomic.Int32
		var id string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct{ Method string }
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch request.Method {
			case "submit":
				submitted.Add(1)
				fmt.Fprintf(w, `{"result":{"status":"success","engine_result":%q}}`, tc.engine)
			case "tx":
				if !closed.Load() || tc.outcome == "competing payment" {
					fmt.Fprint(w, `{"result":{"status":"error","error":"txnNotFound"}}`)
					return
				}
				fmt.Fprintf(w, `{"result":{"validated":true,"hash":%q,"meta":{"TransactionResult":%q}}}`, id, tc.outcome)
			case "account_tx":
				history.Add(1)
				fmt.Fprintf(w, `{"result":{"account":%q,"validated":%t,"transactions":[{"validated":true,"hash":%q,"tx_json":{"TransactionType":"Payment","Account":%q,"Sequence":6,"Destination":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},"meta":{"TransactionResult":"tesSUCCESS"}}]}}`, sender, closed.Load(), strings.Repeat("D", 64), sender)
			case "ledger":
				fmt.Fprint(w, `{"result":{"ledger_index":100,"validated":true}}`)
			case "account_info":
				fmt.Fprint(w, `{"result":{"account_data":{"Balance":"999999999960","Sequence":7},"validated":true}}`)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer server.Close()
		client, newErr := xrp.NewClient(s.thorKeys, config.BifrostChainConfiguration{
			ChainID: common.XRPChain, RPCHost: server.URL, SignerCacheExpiry: time.Hour,
			BlockScanner: config.BifrostBlockScannerConfiguration{ChainID: common.XRPChain, StartBlockHeight: 1},
		}, nil, s.bridge, s.metrics)
		c.Assert(newErr, IsNil)
		defer client.Stop()
		id, err = client.SignedTxID(payload)
		c.Assert(err, IsNil)
		sign.chains[common.XRPChain] = &healthyXRPClient{client}
		queue, openErr := NewSignerStore("", config.LevelDBOptions{}, "")
		c.Assert(openErr, IsNil)
		sign.storage, sign.m, sign.localPubKeyECDSA = queue, s.metrics, vault.PubKey
		observer := &destinationTestObserver{}
		sign.observer, sign.cfg.Signer.AutoObserve = observer, true
		item := NewTxOutStoreItem(90, types.TxOutItem{
			Chain: common.XRPChain, VaultPubKey: vault.PubKey, ToAddress: to, Memo: outboundHaltOutMemo,
			Coins: common.NewCoins(common.NewCoin(common.XRPAsset, cosmos.NewUint(100000000))), GasRate: 750000,
		}, 0)
		item.SignedTx, item.Observation = payload, &types.TxInItem{Tx: id}
		c.Assert(queue.Set(item), IsNil)
		sign.processTransaction(item)
		saved, readErr := queue.Get(item.Key())
		c.Assert(readErr, IsNil)
		c.Assert(saved.PendingTxID, Equals, id, Commentf("%s", tc.engine))
		c.Assert(saved.SignedTx, DeepEquals, payload)
		c.Assert(observer.observations.Load(), Equals, int32(0))
		closed.Store(true)
		sign.processTransaction(saved)
		c.Assert(queue.List(), HasLen, 0, Commentf("%s", tc.engine))
		pending, readErr := queue.CacheRepairPending(item.TxOutItem.CacheHash())
		c.Assert(readErr, IsNil)
		c.Assert(pending, Equals, false)
		if tc.outcome == "competing payment" {
			c.Assert(history.Load(), Equals, int32(2))
			c.Assert(submitted.Load(), Equals, int32(2))
		} else {
			c.Assert(submitted.Load(), Equals, int32(1))
		}
		next := item.TxOutItem
		next.VaultPubKey = nextVault
		c.Assert(next.CacheHash(), Equals, item.TxOutItem.CacheHash())
		signed, _, _, signErr := client.SignTx(next, 400)
		c.Assert(signErr, IsNil)
		if tc.outcome == "tesSUCCESS" {
			c.Assert(observer.observations.Load(), Equals, int32(1))
			c.Assert(signed, HasLen, 0)
		} else {
			c.Assert(observer.observations.Load(), Equals, int32(0))
			c.Assert(len(signed) > 0, Equals, true, Commentf("%s", tc.engine))
		}
		c.Assert(queue.Close(), IsNil)
	}
}

type healthyTRONClient struct{ *tron.TronClient }

func (*healthyTRONClient) IsBlockScannerHealthy() bool { return true }

func (s *SignSuite) TestTRONSubmissionRetriesIdenticalBytes(c *C) {
	sign, bridge, vault := outboundHaltSigner(c, nil)
	bridge.keysignErr = nil
	tx := tronapi.Transaction{RawData: tronapi.RawData{Timestamp: 1}, Signature: []string{"01"}}
	c.Assert(tx.Rehash(), IsNil)
	payload, err := json.Marshal(tx)
	c.Assert(err, IsNil)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got tronapi.Transaction
		if json.NewDecoder(r.Body).Decode(&got) != nil || got.TxId != tx.TxId || len(got.Signature) != 1 || got.Signature[0] != "01" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch requests.Add(1) {
		case 1:
			fmt.Fprint(w, `{"result":`)
		case 2:
			fmt.Fprint(w, `{"result":false,"code":"SERVER_BUSY"}`)
		default:
			fmt.Fprint(w, `{"result":true}`)
		}
	}))
	defer server.Close()
	client, err := tron.NewTronClient(s.thorKeys, config.BifrostChainConfiguration{
		ChainID: common.TRONChain, APIHost: server.URL, RPCHost: server.URL, SignerCacheExpiry: time.Hour,
		BlockScanner: config.BifrostBlockScannerConfiguration{ChainID: common.TRONChain, StartBlockHeight: 1, HTTPRequestTimeout: 2 * time.Second},
	}, nil, s.bridge, s.metrics, sign.pubkeyMgr, nil)
	c.Assert(err, IsNil)
	defer client.Stop()
	queue, err := NewSignerStore("", config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer queue.Close()
	sign.storage, sign.m, sign.localPubKeyECDSA = queue, s.metrics, vault.PubKey
	sign.chains[common.TRONChain] = &healthyTRONClient{client}
	observer := &destinationTestObserver{}
	sign.observer, sign.cfg.Signer.AutoObserve = observer, true
	item := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.TRONChain, VaultPubKey: vault.PubKey, ToAddress: "TU6nEM4GTca2L5AuDTnY1qp1rkQ2t8NxvM", Memo: outboundHaltOutMemo,
	}, 0)
	item.SignedTx, item.Observation = payload, &types.TxInItem{Tx: tx.TxId}
	c.Assert(queue.Set(item), IsNil)
	for attempt := 1; attempt <= 3; attempt++ {
		items := queue.List()
		c.Assert(items, HasLen, 1)
		c.Assert(items[0].SignedTx, DeepEquals, payload)
		sign.processTransaction(items[0])
		c.Assert(int(requests.Load()), Equals, attempt)
		pending, readErr := queue.CacheRepairPending(item.TxOutItem.CacheHash())
		c.Assert(readErr, IsNil)
		c.Assert(pending, Equals, attempt < 3)
		if pending {
			c.Assert(observer.observations.Load(), Equals, int32(0))
		}
	}
	c.Assert(queue.List(), HasLen, 0)
	c.Assert(observer.observations.Load(), Equals, int32(1))
}

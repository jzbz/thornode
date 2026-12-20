package observer

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
)

type durableObserverTestClient struct {
	mockChainClient
	err    error
	calls  int
	during func(types.TxInItem)
}

func (c *durableObserverTestClient) GetChain() common.Chain { return common.XMRChain }

func (c *durableObserverTestClient) OnObservedTxInDurable(item types.TxInItem, _ int64) error {
	c.calls++
	if c.during != nil {
		c.during(item)
	}
	return c.err
}

type solDurableObserverTestClient struct {
	chainclients.ChainClient
	durableErr      error
	durableItems    []types.TxInItem
	nonDurableItems []types.TxInItem
}

func (c *solDurableObserverTestClient) GetChain() common.Chain { return common.SOLChain }

func (c *solDurableObserverTestClient) OnObservedTxInDurable(item types.TxInItem, _ int64) error {
	c.durableItems = append(c.durableItems, item)
	return c.durableErr
}

func (c *solDurableObserverTestClient) OnObservedTxIn(item types.TxInItem, _ int64) {
	c.nonDurableItems = append(c.nonDurableItems, item)
}

func addSOLObserverCommitDeck(t *testing.T, observer *Observer, mempool bool) (txInKey, common.ObservedTx) {
	t.Helper()

	item := &types.TxInItem{
		BlockHeight:         100,
		Tx:                  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Memo:                "OUT:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Sender:              "source-vault",
		To:                  "recipient",
		Coins:               common.NewCoins(common.NewCoin(common.SOLAsset, cosmos.NewUint(10))),
		Gas:                 common.Gas{common.NewCoin(common.SOLAsset, cosmos.NewUint(1))},
		ObservedVaultPubKey: common.EmptyPubKey,
	}
	deck := &types.TxIn{
		Chain:                  common.SOLChain,
		Filtered:               true,
		MemPool:                mempool,
		AllowFutureObservation: mempool,
		TxArray:                []*types.TxInItem{item},
	}
	key := TxInKey(deck)
	observer.onDeck[key] = deck
	if err := observer.storage.AddOrUpdateTx(deck); err != nil {
		t.Fatalf("persist SOL observer deck: %v", err)
	}

	committed := common.NewObservedTx(common.Tx{
		ID:          common.TxID(item.Tx),
		Chain:       common.SOLChain,
		FromAddress: common.Address(item.Sender),
		ToAddress:   common.Address(item.To),
		Coins:       item.Coins,
		Gas:         item.Gas,
		Memo:        item.Memo,
	}, item.BlockHeight, common.EmptyPubKey, item.BlockHeight)
	return key, committed
}

func TestObservedSOLCommitUsesDurableCallbackBeforeDeckRemoval(t *testing.T) {
	observer, _, cleanup := newPersistenceCallbackObserver(t)
	defer cleanup()

	client := &solDurableObserverTestClient{}
	observer.chains[common.SOLChain] = client
	key, committed := addSOLObserverCommitDeck(t, observer, false)

	client.durableErr = errors.New("signer cache unavailable")
	observer.handleObservedTxCommitted(committed, false)
	if len(client.durableItems) != 1 {
		t.Fatalf("durable SOL callback calls = %d, want 1", len(client.durableItems))
	}
	if client.durableItems[0].CommittedUnFinalised {
		t.Fatal("finalized scanner callback was marked unfinalized")
	}
	if len(client.nonDurableItems) != 0 {
		t.Fatalf("non-durable SOL callback calls = %d, want 0", len(client.nonDurableItems))
	}
	if _, ok := observer.onDeck[key]; !ok {
		t.Fatal("observer removed finalized SOL deck after durable callback failure")
	}
	persisted, err := observer.storage.GetOnDeckTxs()
	if err != nil || len(persisted) != 1 {
		t.Fatalf("durable callback failure did not retain stored SOL deck: deck=%#v err=%v", persisted, err)
	}

	client.durableErr = nil
	observer.handleObservedTxCommitted(committed, false)
	if len(client.durableItems) != 2 {
		t.Fatalf("durable SOL callback calls = %d, want 2", len(client.durableItems))
	}
	if len(client.nonDurableItems) != 0 {
		t.Fatalf("non-durable SOL callback calls = %d, want 0", len(client.nonDurableItems))
	}
	if _, ok := observer.onDeck[key]; ok {
		t.Fatal("observer retained finalized SOL deck after durable callback success")
	}
	persisted, err = observer.storage.GetOnDeckTxs()
	if err != nil || len(persisted) != 0 {
		t.Fatalf("finalized SOL deck remained stored after durable callback success: deck=%#v err=%v", persisted, err)
	}
}

func TestObservedSOLSignTimeProvenanceSurvivesDeckRestore(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "observer")
	storage, err := NewObserverStorage(dbDir, config.LevelDBOptions{})
	if err != nil {
		t.Fatalf("open observer storage: %v", err)
	}
	written := &Observer{
		logger:  zerolog.Nop(),
		onDeck:  make(map[txInKey]*types.TxIn),
		lock:    &sync.Mutex{},
		storage: storage,
	}
	key, committed := addSOLObserverCommitDeck(t, written, true)
	if closeErr := storage.Close(); closeErr != nil {
		t.Fatalf("close observer storage: %v", closeErr)
	}

	reopened, err := NewObserverStorage(dbDir, config.LevelDBOptions{})
	if err != nil {
		t.Fatalf("reopen observer storage: %v", err)
	}
	defer reopened.Close()
	client := &solDurableObserverTestClient{}
	observer := &Observer{
		logger:  zerolog.Nop(),
		chains:  map[common.Chain]chainclients.ChainClient{common.SOLChain: client},
		onDeck:  make(map[txInKey]*types.TxIn),
		lock:    &sync.Mutex{},
		storage: reopened,
	}
	if err := observer.restoreDeck(); err != nil {
		t.Fatalf("restore observer deck: %v", err)
	}
	restored, ok := observer.onDeck[key]
	if !ok || !restored.MemPool || !restored.AllowFutureObservation {
		t.Fatalf("restored SOL sign-time provenance = %#v", restored)
	}

	observer.handleObservedTxCommitted(committed, true)
	if len(client.durableItems) != 1 {
		t.Fatalf("durable SOL callback calls = %d, want 1", len(client.durableItems))
	}
	if !client.durableItems[0].CommittedUnFinalised {
		t.Fatal("restored SOL sign-time callback lost unfinalized provenance")
	}
	if len(client.nonDurableItems) != 0 {
		t.Fatalf("non-durable SOL callback calls = %d, want 0", len(client.nonDurableItems))
	}
}

func TestObservedSOLScannerRequiresFinalCommit(t *testing.T) {
	observer, _, cleanup := newPersistenceCallbackObserver(t)
	defer cleanup()
	client := &solDurableObserverTestClient{}
	observer.chains[common.SOLChain] = client
	key, final := addSOLObserverCommitDeck(t, observer, false)
	pending := final
	pending.BlockHeight--
	observer.handleObservedTxCommitted(pending, false)
	if len(client.durableItems) != 1 || !client.durableItems[0].CommittedUnFinalised || observer.onDeck[key] == nil {
		t.Fatal("non-final scanner commit must keep the SOL receipt provisional and retain the deck")
	}
	observer.handleObservedTxCommitted(final, false)
	if len(client.durableItems) != 2 || client.durableItems[1].CommittedUnFinalised || observer.onDeck[key] != nil {
		t.Fatal("final scanner commit must clear the previous non-final flag and retire the deck")
	}
}

func TestObserverWaitsForDurableChainCallbackBeforeDeckMutation(t *testing.T) {
	storage, err := NewObserverStorage(filepath.Join(t.TempDir(), "observer"), config.LevelDBOptions{})
	if err != nil {
		t.Fatalf("open observer storage: %v", err)
	}
	defer storage.Close()

	client := &durableObserverTestClient{}
	observer := &Observer{
		logger:  zerolog.Nop(),
		chains:  map[common.Chain]chainclients.ChainClient{common.XMRChain: client},
		onDeck:  make(map[txInKey]*types.TxIn),
		lock:    &sync.Mutex{},
		storage: storage,
	}
	txID := common.TxID("3d8ad5e2a238d4a64e3a9b8994bdbee22cdd2af8dcf4484dfaadd5cc4f19be2d")
	inboundID := "0b12ab7c106c00572e5a5d4905bfa693f07248bb035bbc28b688cec23fb52122"
	coins := common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(25)))
	deck := &types.TxIn{
		Chain:                common.XMRChain,
		ConfirmationRequired: 10,
		TxArray: []*types.TxInItem{{
			BlockHeight:         100,
			Tx:                  txID.String(),
			Memo:                "OUT:" + inboundID,
			Sender:              "vault-source",
			To:                  "recipient",
			Coins:               coins,
			ObservedVaultPubKey: common.EmptyPubKey,
		}},
	}
	key := TxInKey(deck)
	observer.onDeck[key] = deck
	if err = storage.AddOrUpdateTx(deck); err != nil {
		t.Fatalf("persist observer deck: %v", err)
	}
	committed := common.ObservedTx{
		Tx: common.Tx{
			ID:          txID,
			Chain:       common.XMRChain,
			FromAddress: common.Address("vault-source"),
			ToAddress:   common.Address("recipient"),
			Coins:       coins,
			Memo:        "OUT:" + inboundID,
		},
		BlockHeight:    100,
		XmrMinedHeight: 100,
		FinaliseHeight: 110,
		ObservedPubKey: common.EmptyPubKey,
	}

	client.err = errors.New("claim db unavailable")
	observer.handleObservedTxCommitted(committed, false)
	if observer.onDeck[key].TxArray[0].CommittedUnFinalised {
		t.Fatal("observer marked item committed after durable callback failure")
	}
	persisted, err := storage.GetOnDeckTxs()
	if err != nil || len(persisted) != 1 || persisted[0].TxArray[0].CommittedUnFinalised {
		t.Fatalf("durable callback failure mutated stored deck: deck=%#v err=%v", persisted, err)
	}

	client.err = nil
	observer.handleObservedTxCommitted(committed, false)
	if !observer.onDeck[key].TxArray[0].CommittedUnFinalised {
		t.Fatal("observer did not persist committed-unfinalized state after callback success")
	}

	final := committed
	final.BlockHeight = final.FinaliseHeight
	client.err = errors.New("final tombstone unavailable")
	client.during = func(item types.TxInItem) {
		if item.CommittedUnFinalised {
			t.Error("final callback retained committed-unfinalized flag")
		}
		if _, ok := observer.onDeck[key]; !ok {
			t.Error("observer deleted deck before durable final callback")
		}
	}
	observer.handleObservedTxCommitted(final, false)
	if _, ok := observer.onDeck[key]; !ok {
		t.Fatal("observer deleted deck after durable final callback failure")
	}

	client.err = nil
	observer.handleObservedTxCommitted(final, false)
	if _, ok := observer.onDeck[key]; ok {
		t.Fatal("observer retained deck after durable final callback and storage deletion succeeded")
	}
	persisted, err = storage.GetOnDeckTxs()
	if err != nil || len(persisted) != 0 {
		t.Fatalf("finalized deck remained in storage: deck=%#v err=%v", persisted, err)
	}
}

package evm

import (
	"errors"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

const (
	vaultTestERC20A = "0x3b7fa4dd21c6f9ba3ca375217ead7cab9d6bf483"
	vaultTestERC20B = "0xdac17f958d2ee523a2206206994597c13d831ec7"
)

// testVaultSource answers no read in batches, so every read is made alone.
// Each single read is held until hold reads are in flight, or 1 s has passed,
// and the most reads seen at once are recorded. A read of a token in fail
// fails for owner failOwner. A read returns 1 for the gas asset and 2 for
// any token.
type testVaultSource struct {
	hold      int64
	failOwner string
	fail      map[string]bool
	inFlight  atomic.Int64
	maxSeen   atomic.Int64
}

func (t *testVaultSource) source() VaultBalanceSource {
	return VaultBalanceSource{
		Batch: func(reads []BalanceRead, _ *big.Int) []*big.Int { return make([]*big.Int, len(reads)) },
		Read: func(read BalanceRead, _ *big.Int) (*big.Int, error) {
			n := t.inFlight.Add(1)
			defer t.inFlight.Add(-1)
			for seen := t.maxSeen.Load(); n > seen && !t.maxSeen.CompareAndSwap(seen, n); seen = t.maxSeen.Load() {
			}
			deadline := time.Now().Add(time.Second)
			for t.inFlight.Load() < t.hold && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if read.Addr == t.failOwner && t.fail[read.Token] {
				return nil, errors.New("unavailable")
			}
			if IsNative(read.Token) {
				return big.NewInt(1), nil
			}
			return big.NewInt(2), nil
		},
		TokenAddr: func(asset common.Asset) string {
			if asset.IsGasAsset() {
				return NativeTokenAddr
			}
			return strings.ToLower(asset.Symbol.String()[len("TKN-"):])
		},
		Convert: func(_ string, balance *big.Int) cosmos.Uint { return cosmos.NewUintFromBigInt(balance) },
		Logger:  zerolog.Nop(),
	}
}

func testVaultQueries(t *testing.T) []VaultBalanceQuery {
	t.Helper()
	asset := func(token string) common.Asset {
		a, err := common.NewAsset("AVAX.TKN-" + token)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	return []VaultBalanceQuery{
		{Addr: "vault0", Router: "router", Assets: []common.Asset{common.AVAXAsset, asset(vaultTestERC20A)}},
		{Addr: "vault1", Router: "router", Assets: []common.Asset{common.AVAXAsset, asset(vaultTestERC20A), asset(vaultTestERC20B)}},
	}
}

func TestReadVaultCoinsReadsUnansweredReadsTogether(t *testing.T) {
	src := &testVaultSource{hold: 5}
	coins := src.source().ReadVaultCoins(testVaultQueries(t), big.NewInt(100))

	// Every read waits up to 1 s for the others, so any overlap shows the
	// single reads are concurrent.
	if seen := src.maxSeen.Load(); seen < 2 {
		t.Errorf("saw at most %d single reads at once, want them made together", seen)
	}
	if len(coins) != 2 || len(coins[0]) != 2 || len(coins[1]) != 3 {
		t.Fatalf("coins = %v, want every asset of both vaults", coins)
	}
	for i, vault := range coins {
		for _, coin := range vault {
			want := uint64(2)
			if coin.Asset.IsGasAsset() {
				want = 1
			}
			if coin.Amount.Uint64() != want {
				t.Errorf("vault %d %s = %s, want %d", i, coin.Asset, coin.Amount, want)
			}
		}
	}
}

func TestVaultAccountsFailsAVaultWithOneBalanceUnread(t *testing.T) {
	src := &testVaultSource{failOwner: "vault1", fail: map[string]bool{vaultTestERC20B: true}}
	accounts, readErrs := src.source().VaultAccounts(testVaultQueries(t), big.NewInt(100))

	if readErrs[0] != nil || len(accounts[0].Coins) != 2 {
		t.Errorf("vault0: account %v, error %v; want both balances", accounts[0], readErrs[0])
	}
	// vault1's gas asset and token A read fine, but token B didn't: a missing
	// coin would read as zero and report the vault insolvent.
	if readErrs[1] == nil {
		t.Errorf("vault1: account %v, want an error for its unread balance", accounts[1])
	}
}

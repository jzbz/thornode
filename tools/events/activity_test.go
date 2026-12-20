package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/common"
	openapi "gitlab.com/thorchain/thornode/v3/openapi/gen"
	"gitlab.com/thorchain/thornode/v3/tools/events/pkg/config"
	"gitlab.com/thorchain/thornode/v3/tools/events/pkg/util"
	"gitlab.com/thorchain/thornode/v3/tools/thorscan"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func inactiveVaultInboundBlock(height, code int64, txID common.TxID, vault common.PubKey) *thorscan.BlockResponse {
	msg := &types.MsgObservedTxQuorum{
		QuoTx: &common.QuorumTx{
			ObsTx: common.ObservedTx{
				Tx: common.Tx{
					ID:    txID,
					Chain: common.XRPChain,
					Memo:  "=:a:0x18789C94642C5295CFC1B344F60A3A24fD7eCc39",
				},
				ObservedPubKey: vault,
			},
			Inbound: true,
		},
	}

	block := &thorscan.BlockResponse{}
	block.Header.Height = height
	block.Txs = []thorscan.BlockTx{{
		BlockTx: openapi.BlockTx{Result: openapi.BlockTxResult{Code: &code}},
		Tx:      keysignFailureTestTx{msgs: []sdk.Msg{msg}},
	}}
	return block
}

// A rejected MsgObservedTxQuorum (mainnet: XRP Batch inner tx EA7A21DB…, code 6
// "must have at least 1 gas coin", re-injected every block, see #3415) has no
// voter, so the consensus lookup 400s on every retry of every block and the
// scanner falls behind the chain. It must be skipped without any lookup or alert.
func TestInactiveVaultInboundsSkipsFailedTx(t *testing.T) {
	var lookups, alerts atomic.Int64

	thornode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/thorchain/tx/") {
			lookups.Add(1)
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer thornode.Close()

	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		alerts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer discord.Close()

	orig := config.Get()
	defer config.Set(orig)
	cfg := orig
	cfg.Network = "mainnet"
	cfg.MaxRetries = 0
	cfg.StoragePath = t.TempDir()
	cfg.Endpoints.Thornode = thornode.URL
	cfg.Endpoints.CacheSize = 16
	cfg.Notifications.Activity.Discord = discord.URL
	config.Set(cfg)
	util.InitCache()

	origVaults := vaults
	defer func() { vaults = origVaults }()
	vaults = &Vaults{Active: map[string]bool{}, Retiring: map[string]bool{}, Height: 1}

	txID := common.TxID("EA7A21DB61668C7352ECBAB2B411D4BD51D5C4A191615BB5AE7948FF806D6C16")
	vault := common.PubKey("thorpub1addwnpepqgwpafz6l99mkevlz7spaezgzcxy5t2896hgm7e6kytqrkmulex4wxjp8az")

	// the same rejected observation in consecutive blocks
	for height := int64(28993638); height < 28993641; height++ {
		InactiveVaultInbounds(inactiveVaultInboundBlock(height, 6, txID, vault))
	}
	require.Zero(t, lookups.Load(), "failed observation must not be looked up")
	require.Zero(t, alerts.Load(), "failed observation must not alert")

	// a successful inbound to the inactive vault still alerts once, and repeats in
	// later blocks are skipped as seen without paying for the failing lookup again
	for height := int64(28993641); height < 28993644; height++ {
		InactiveVaultInbounds(inactiveVaultInboundBlock(height, 0, txID, vault))
	}
	require.Equal(t, int64(1), lookups.Load(), "seen inbound must not be looked up again")
	require.Equal(t, int64(1), alerts.Load(), "seen inbound must alert once")
}

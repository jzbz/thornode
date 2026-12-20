//go:build !testnet && !mocknet
// +build !testnet,!mocknet

package utxo

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/rs/zerolog"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// An inbound needs the same confirmations whether its block's miner paid
// itself transparently or into Ironwood, with and without a
// MaxConfirmations-ZEC cap of 72. Counting the transparent outputs alone, the
// shielded case would need 24, 240 and 2,400 (the amount over the funding
// stream), or 24, 72 and 72 under the cap.
func (s *ZcashSuite) TestConfirmationCountShieldedCoinbase(c *C) {
	// The shared thornode mock answers -1 for MaxConfirmations-ZEC; this proxy
	// answers 72 and forwards everything else.
	target, err := url.Parse("http://" + s.thorApi.Listener.Addr().String())
	c.Assert(err, IsNil)
	proxy := httputil.NewSingleHostReverseProxy(target)
	capped := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/thorchain/mimir/key/MaxConfirmations-ZEC" {
			_, _ = rw.Write([]byte("72"))
			return
		}
		proxy.ServeHTTP(rw, req)
	}))
	defer capped.Close()
	cappedBridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       capped.Listener.Addr().String(),
		SignerName:      bob,
		SignerPasswd:    password,
		ChainHomeFolder: filepath.Join(os.TempDir(), strconv.Itoa(time.Now().Nanosecond()), ".thorcli"),
	}, s.m, s.keys)
	c.Assert(err, IsNil)

	for _, tc := range []struct {
		zec    uint64
		bridge thorclient.ThorchainBridge
		want   int64
	}{
		// amount / 0.45843334 ZEC
		{zec: 1, bridge: s.bridge, want: 2},
		{zec: 10, bridge: s.bridge, want: 21},
		{zec: 100, bridge: s.bridge, want: 218},
		{zec: 1, bridge: cappedBridge, want: 2},
		{zec: 10, bridge: cappedBridge, want: 21},
		{zec: 100, bridge: cappedBridge, want: 72},
	} {
		for _, shielded := range []bool{false, true} {
			server := newZecCoinbaseRPCServer(zecTestBlock(shielded))
			rpcClient, err := rpc.NewClient(server.Listener.Addr().String(), "user", "pass", 1, 10*time.Second, common.ZECChain, zerolog.Nop())
			c.Assert(err, IsNil)
			s.client.rpc = rpcClient
			s.client.bridge = tc.bridge

			txIn := types.TxIn{
				Chain: common.ZECChain,
				TxArray: []*types.TxInItem{{
					BlockHeight:         100,
					Tx:                  "24ed2d26fd5d4e0e8fa86633e40faf1bdfc8d1903b1cd02855286312d48818a2",
					Sender:              "t1KstPVzcNEK4ZeZeBh3GenuvfAJ6qfhVZP",
					To:                  "t1RMxNfN8Q7iwZw7UJB4CqzatxsBmGeYMe2",
					Coins:               common.Coins{common.NewCoin(common.ZECAsset, cosmos.NewUint(tc.zec*common.One))},
					Memo:                "MEMO",
					ObservedVaultPubKey: ttypes.GetRandomPubKey(),
				}},
				Filtered: true,
			}
			c.Check(s.client.GetConfirmationCount(txIn), Equals, tc.want,
				Commentf("%d ZEC, capped=%v, shielded=%v", tc.zec, tc.bridge == cappedBridge, shielded))
			server.Close()
		}
	}
}

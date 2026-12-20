package utxo

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/rpc"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
)

const (
	zecTestBlockHash = "0000000000000000000000000000000000000000000000000000000000000001"
	// NU7 per-block amounts: the Zcash Community Grants funding stream and the
	// miner share of the 0.52083333 ZEC subsidy.
	zecTestFundingStreamZat = 4_166_666
	zecTestMinerShareZat    = 41_666_668
	zecTestFeesZat          = 10_000
)

// zecTestBlock is a getblock verbosity-2 result whose coinbase pays the miner
// share and fees either transparently or into the Ironwood pool.
func zecTestBlock(shieldedMiner bool) json.RawMessage {
	miner := zecTestMinerShareZat + zecTestFeesZat
	vout := fmt.Sprintf(`{"value":%.8f,"valueZat":%d,"n":0,"scriptPubKey":{"type":"pubkeyhash"}}`,
		float64(zecTestFundingStreamZat)/1e8, zecTestFundingStreamZat)
	ironwood := `{"actions":[],"valueBalance":0.0,"valueBalanceZat":0}`
	if shieldedMiner {
		ironwood = fmt.Sprintf(`{"actions":[{}],"valueBalance":%.8f,"valueBalanceZat":%d}`, -float64(miner)/1e8, -miner)
	} else {
		vout = fmt.Sprintf(`{"value":%.8f,"valueZat":%d,"n":0,"scriptPubKey":{"type":"pubkeyhash"}},`,
			float64(miner)/1e8, miner) + strings.Replace(vout, `"n":0`, `"n":1`, 1)
	}
	return json.RawMessage(fmt.Sprintf(`{"hash":%q,"height":100,"tx":[{
		"txid":"00000000000000000000000000000000000000000000000000000000000000aa",
		"version":6,
		"vin":[{"coinbase":"0164","sequence":4294967295}],
		"vout":[%s],
		"vShieldedOutput":[],"valueBalance":0.0,"valueBalanceZat":0,
		"orchard":{"actions":[],"valueBalance":0.0,"valueBalanceZat":0},
		"ironwood":%s
	}]}`, zecTestBlockHash, vout, ironwood))
}

// newZecCoinbaseRPCServer answers getblockhash and getblock (with block) the
// way Zebra does, for the ZEC JSON-RPC client.
func newZecCoinbaseRPCServer(block json.RawMessage) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var r struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &r)
		result := json.RawMessage(`null`)
		switch r.Method {
		case "getblockhash":
			result, _ = json.Marshal(zecTestBlockHash)
		case "getblock":
			result = block
		}
		resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": r.ID, "result": result, "error": nil})
		_, _ = rw.Write(resp)
	}))
}

func newZecCoinbaseTestClient(t *testing.T, chain common.Chain, block json.RawMessage) *Client {
	t.Helper()
	server := newZecCoinbaseRPCServer(block)
	t.Cleanup(server.Close)
	rpcClient, err := rpc.NewClient(server.Listener.Addr().String(), "user", "pass", 1, 10*time.Second, chain, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	return &Client{log: zerolog.Nop(), rpc: rpcClient, cfg: config.BifrostChainConfiguration{ChainID: chain}}
}

func TestZecCoinbaseShieldedValue(t *testing.T) {
	coinbase := func(fields string) json.RawMessage {
		return json.RawMessage(`{"tx":[{"txid":"aa","vin":[{"coinbase":"01"}]` + fields + `}]}`)
	}
	for _, tc := range []struct {
		name    string
		raw     json.RawMessage
		want    int64
		wantErr string
	}{
		{name: "transparent", raw: coinbase(`,"valueBalanceZat":0,"orchard":{"valueBalanceZat":0},"ironwood":{"valueBalanceZat":0}`), want: 0},
		{name: "no shielded bundles", raw: coinbase(``), want: 0},
		{name: "ironwood", raw: coinbase(`,"ironwood":{"valueBalanceZat":-41676668}`), want: 41_676_668},
		{name: "all three pools", raw: coinbase(`,"valueBalanceZat":-1,"orchard":{"valueBalanceZat":-20},"ironwood":{"valueBalanceZat":-300}`), want: 321},
		{
			name: "coinbase after another tx",
			raw:  json.RawMessage(`{"tx":[{"txid":"bb","vin":[{"txid":"cc","vout":0}],"ironwood":{"valueBalanceZat":-7}},{"txid":"aa","vin":[{"coinbase":"01"}],"ironwood":{"valueBalanceZat":-5}}]}`),
			want: 5,
		},
		{name: "positive balance", raw: coinbase(`,"orchard":{"valueBalanceZat":1}`), wantErr: "invalid shielded value balance 1"},
		{name: "beyond max money", raw: coinbase(`,"ironwood":{"valueBalanceZat":-2100000000000001}`), wantErr: "invalid shielded value balance"},
		{name: "no coinbase", raw: json.RawMessage(`{"tx":[{"txid":"bb","vin":[{"txid":"cc","vout":0}]}]}`), wantErr: "fail to find the ZEC coinbase tx"},
		{name: "not json", raw: json.RawMessage(`{"tx":`), wantErr: "fail to decode ZEC block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := zecCoinbaseShieldedValue(tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %d, %v; want error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

// A ZEC coinbase that pays its miner share into Ironwood has the same coinbase
// value as one that pays it transparently, on both the scanned (cached) and the
// uncached path.
func TestZecCoinbaseValueCountsShieldedMinerShare(t *testing.T) {
	want := int64(zecTestFundingStreamZat + zecTestMinerShareZat + zecTestFeesZat)
	for _, shielded := range []bool{false, true} {
		c := newZecCoinbaseTestClient(t, common.ZECChain, zecTestBlock(shielded))
		if got, err := c.getCoinbaseValue(100); err != nil || got != want {
			t.Fatalf("shielded=%v uncached: got %d, %v; want %d", shielded, got, err, want)
		}
		if _, err := c.getBlock(100); err != nil {
			t.Fatal(err)
		}
		if got, ok := c.coinbases.get(100, zecTestBlockHash); !ok || got != want {
			t.Fatalf("shielded=%v cached: got %d, %v; want %d", shielded, got, ok, want)
		}
	}
}

// Other chains keep counting the transparent outputs only, and a ZEC block
// whose shielded value balance cannot be read falls back to that as well.
func TestCoinbaseValueTransparentOnlyFallback(t *testing.T) {
	btc := newZecCoinbaseTestClient(t, common.BTCChain, zecTestBlock(true))
	if got, err := btc.getCoinbaseValue(100); err != nil || got != zecTestFundingStreamZat {
		t.Fatalf("BTC: got %d, %v; want %d", got, err, zecTestFundingStreamZat)
	}

	bad := json.RawMessage(strings.Replace(string(zecTestBlock(false)),
		`"ironwood":{"actions":[],"valueBalance":0.0,"valueBalanceZat":0}`,
		`"ironwood":{"actions":[],"valueBalance":0.0,"valueBalanceZat":5}`, 1))
	zec := newZecCoinbaseTestClient(t, common.ZECChain, bad)
	want := int64(zecTestFundingStreamZat + zecTestMinerShareZat + zecTestFeesZat)
	if got, err := zec.getCoinbaseValue(100); err != nil || got != want {
		t.Fatalf("ZEC with a bad balance: got %d, %v; want %d", got, err, want)
	}
}

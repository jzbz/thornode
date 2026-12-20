package thornode

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitlab.com/thorchain/thornode/v3/common"
	sdk "gitlab.com/thorchain/thornode/v3/common/cosmos"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func appendBytesField(buf []byte, field uint64, b []byte) []byte {
	buf = binary.AppendUvarint(buf, field<<3|2)
	buf = binary.AppendUvarint(buf, uint64(len(b)))
	return append(buf, b...)
}

// encodeKVPairs builds the cosmos-sdk kv.Pairs wire format the /subspace query returns.
func encodeKVPairs(t *testing.T, voters ...thortypes.SolvencyVoter) []byte {
	t.Helper()
	var out []byte
	for _, voter := range voters {
		value, err := voter.Marshal()
		if err != nil {
			t.Fatalf("marshal voter: %v", err)
		}
		var pair []byte
		pair = appendBytesField(pair, 1, []byte("solvency_voter//BTC-"+voter.Id.String()))
		pair = appendBytesField(pair, 2, value)
		out = appendBytesField(out, 1, pair)
	}
	return out
}

func abciQueryBody(value []byte) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":-1,"result":{"response":{"code":0,"log":"","value":%q,"height":"42"}}}`,
		base64.StdEncoding.EncodeToString(value))
}

func testSolvencyVoters() []thortypes.SolvencyVoter {
	return []thortypes.SolvencyVoter{
		{
			Id:                   common.TxID("A1B2C3D4E5F60718293A4B5C6D7E8F90A1B2C3D4E5F60718293A4B5C6D7E8F90"),
			Chain:                common.BTCChain,
			PubKey:               common.PubKey("tthorpub1vault"),
			Coins:                common.NewCoins(common.NewCoin(common.BTCAsset, sdk.NewUint(12345))),
			Height:               500,
			ConsensusBlockHeight: 120,
			Signers:              []string{"tthor1dog", "tthor1fox"},
		},
		{
			Id:      common.TxID("0F0E0D0C0B0A09080706050403020100F0E0D0C0B0A090807060504030201000"),
			Chain:   common.BTCChain,
			PubKey:  common.PubKey("tthorpub1vault"),
			Coins:   common.NewCoins(common.NewCoin(common.BTCAsset, sdk.NewUint(999))),
			Height:  500,
			Signers: []string{"tthor1cat"},
		},
	}
}

func TestDecodeSolvencyVoterQuery(t *testing.T) {
	want := testSolvencyVoters()
	got, err := decodeSolvencyVoterQuery([]byte(abciQueryBody(encodeKVPairs(t, want...))))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d voters, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Id != want[i].Id || got[i].Height != want[i].Height ||
			got[i].ConsensusBlockHeight != want[i].ConsensusBlockHeight ||
			strings.Join(got[i].Signers, ",") != strings.Join(want[i].Signers, ",") ||
			!got[i].Coins.EqualsEx(want[i].Coins) {
			t.Fatalf("voter %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestDecodeSolvencyVoterQueryEmptyAndErrors(t *testing.T) {
	got, err := decodeSolvencyVoterQuery([]byte(abciQueryBody(nil)))
	if err != nil || len(got) != 0 {
		t.Fatalf("empty subspace: got %v, %v", got, err)
	}

	for name, body := range map[string]string{
		"rpc error":    `{"jsonrpc":"2.0","id":-1,"error":{"message":"Internal error","data":"boom"}}`,
		"query code":   `{"jsonrpc":"2.0","id":-1,"result":{"response":{"code":38,"log":"no such store"}}}`,
		"bad base64":   `{"jsonrpc":"2.0","id":-1,"result":{"response":{"code":0,"value":"!!"}}}`,
		"bad length":   abciQueryBody([]byte{0x0a, 0x7f, 0x01}),
		"bad wiretype": abciQueryBody([]byte{0x0d, 0, 0, 0, 0}),
		"not json":     `<html>`,
	} {
		if _, err = decodeSolvencyVoterQuery([]byte(body)); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestGetSolvencyVotersQueriesChainSubspace(t *testing.T) {
	voters := testSolvencyVoters()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/abci_query" {
			t.Errorf("path: got %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("path"); got != `"/store/thorchain/subspace"` {
			t.Errorf("query path: got %q", got)
		}
		data, err := hex.DecodeString(strings.TrimPrefix(r.URL.Query().Get("data"), "0x"))
		if err != nil || string(data) != "solvency_voter//LTC-" {
			t.Errorf("query data: got %q (%v)", data, err)
		}
		_, _ = w.Write([]byte(abciQueryBody(encodeKVPairs(t, voters...))))
	}))
	defer server.Close()

	originalClient := httpClient
	defer func() { httpClient = originalClient }()
	httpClient = server.Client()
	t.Setenv("BIFROST_THORCHAIN_CHAIN_RPC", server.URL)

	got, err := GetSolvencyVoters(common.LTCChain)
	if err != nil {
		t.Fatalf("GetSolvencyVoters: %v", err)
	}
	if len(got) != len(voters) {
		t.Fatalf("got %d voters, want %d", len(got), len(voters))
	}
}

func TestThornodeRPCURLDefault(t *testing.T) {
	t.Setenv("BIFROST_THORCHAIN_CHAIN_RPC", "")
	if got := thornodeRPCURL(); got != "http://127.0.0.1:26657" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("BIFROST_THORCHAIN_CHAIN_RPC", "localhost:1234")
	if got := thornodeRPCURL(); got != "http://localhost:1234" {
		t.Fatalf("got %q", got)
	}
}

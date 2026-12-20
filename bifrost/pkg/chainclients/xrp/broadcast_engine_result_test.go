package xrp

import (
	"fmt"
	"strings"
	"testing"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	"github.com/Peersyst/xrpl-go/xrpl/rpc"
	"github.com/Peersyst/xrpl-go/xrpl/rpc/testutil"
	"github.com/stretchr/testify/require"

	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
)

// broadcastTx must treat engine results meaning "this tx is already on the
// ledger" as success, and anything else as a failed submit.
func TestBroadcastTxEngineResults(t *testing.T) {
	// Submit decodes the blob client-side and requires a signature field, so the
	// request actually reaches the mock server only with a well-formed blob.
	blob, err := binarycodec.Encode(map[string]any{
		"TransactionType": "Payment",
		"SigningPubKey":   "02" + "11223344556677889900AABBCCDDEEFF11223344556677889900AABBCCDDEEFF",
		"TxnSignature":    "3045022100AA",
	})
	require.NoError(t, err)

	cases := []struct {
		engineResult string
		wantErr      bool
	}{
		{"tesSUCCESS", false},
		{"tefPAST_SEQ", false},
		{"tefALREADY", false},
		{"tecUNFUNDED_PAYMENT", true},
		{"telINSUF_FEE_P", true},
		{"tefMAX_LEDGER", true},
		{"terQUEUED", true},
		{"temMALFORMED", true},
		{"", true},
	}
	for _, tc := range cases {
		t.Run(tc.engineResult, func(t *testing.T) {
			mc := &testutil.JSONRPCMockClient{}
			mc.DoFunc = testutil.MockResponse(
				`{"result":{"engine_result":"`+tc.engineResult+`","status":"success","tx_blob":"`+blob+`"}}`, 200, mc)
			cfg, err := rpc.NewClientConfig("http://testnode/", rpc.WithHTTPClient(mc))
			require.NoError(t, err)
			c := &Client{
				cfg:       config.BifrostChainConfiguration{ChainID: common.XRPChain},
				rpcClient: rpc.NewClient(cfg),
			}

			engineResult, err := c.broadcastTx(blob)
			require.NotNil(t, mc.Spy, "submit must reach the server")
			require.Equal(t, tc.engineResult, engineResult, "broadcastTx must return the engine result")
			if tc.wantErr {
				require.ErrorContains(t, err, tc.engineResult)
				if tc.engineResult == "temMALFORMED" {
					require.ErrorIs(t, err, chainclienttypes.ErrBroadcastRejected)
				} else {
					require.NotErrorIs(t, err, chainclienttypes.ErrBroadcastRejected)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestPastSequenceRequiresValidatedCompetitor(t *testing.T) {
	const (
		sender    = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		recipient = "rQwpQ54X5gJyLGg4QGp3HSkjdf3u37NqiZ"
		other     = "rrrrrrrrrrrrrrrrrrrrrhoLvTp"
	)
	blob, err := binarycodec.Encode(map[string]any{
		"TransactionType": "Payment", "Account": sender, "Destination": recipient, "Sequence": uint32(6),
		"SigningPubKey": "02" + strings.Repeat("12", 32), "TxnSignature": "3045022100AA",
	})
	require.NoError(t, err)
	id := strings.Repeat("A", 64)
	different := strings.Repeat("B", 64)
	for _, tc := range []struct {
		name, account, destination, hash, result string
		sequence                                 int
		validated, release                       bool
	}{
		{"different recipient", sender, other, different, "tesSUCCESS", 6, true, true},
		{"failed payment", sender, recipient, different, "tecPATH_DRY", 6, true, true},
		{"same payout", sender, recipient, different, "tesSUCCESS", 6, true, false},
		{"unvalidated", sender, other, different, "tesSUCCESS", 6, false, false},
		{"foreign sender", recipient, other, different, "tesSUCCESS", 6, true, false},
		{"different sequence", sender, other, different, "tesSUCCESS", 7, true, false},
		{"same hash", sender, other, strings.ToLower(id), "tesSUCCESS", 6, true, false},
		{"missing hash", sender, other, "", "tesSUCCESS", 6, true, false},
		{"missing recipient", sender, "", different, "tesSUCCESS", 6, true, false},
		{"unknown result", sender, other, different, "", 6, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := fmt.Sprintf(`{"result":{"account":%q,"validated":true,"transactions":[
				{"validated":%t,"hash":%q,"tx_json":{"TransactionType":"Payment","Account":%q,"Sequence":%d,"Destination":%q},"meta":{"TransactionResult":%q}}]}}`,
				sender, tc.validated, tc.hash, tc.account, tc.sequence, tc.destination, tc.result)
			mc := &testutil.JSONRPCMockClient{}
			mc.DoFunc = testutil.MockResponse(response, 200, mc)
			cfg, cfgErr := rpc.NewClientConfig("http://testnode/", rpc.WithHTTPClient(mc))
			require.NoError(t, cfgErr)
			client := &Client{rpcClient: rpc.NewClient(cfg)}
			require.Equal(t, tc.release, client.sequenceConsumedByOtherPayment(blob, id))
			require.NotNil(t, mc.Spy)
		})
	}
}

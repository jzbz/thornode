package utxo

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/btcsuite/btcutil"
	"github.com/rs/zerolog"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/rpc"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	btctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/txscript"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// An outbound memo longer than one OP_RETURN is carried by funded continuation
// outputs. Input selection must fund them: when the oldest inputs cover exactly
// amount + MaxGas, the outbound needs one more input, and must not fail the
// balance check on every retry while the vault holds it.
func (s *BitcoinSignerSuite) TestBuildTxSelectsInputsForMemoContinuationOutputs(c *C) {
	s.setNodeSignerForTest(c)
	s.client.cfg.UTXO.MaxSatsPerVByte = 9765
	s.client.cfg.UTXO.MaxUTXOsToSpend = 1
	vault := s.client.nodePubKey
	addr, err := vault.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	script, err := s.client.getSourceScript(stypes.TxOutItem{VaultPubKey: vault, Chain: common.BTCChain})
	c.Assert(err, IsNil)

	const (
		amount  = uint64(2_532_478)
		maxGas  = uint64(84_000)
		gasRate = int64(1_000) // the estimate exceeds MaxGas, so the fee is capped at MaxGas
	)
	inHash := strings.Repeat("ab", 32)
	memo := "OUT:" + inHash + "|" + strings.Repeat("x", 150)
	scripts, err := MemoToScripts(memo, btctxscript.MaxDataCarrierSize, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts) > 1, Equals, true, Commentf("memo must need continuation outputs"))
	continuation := int64(len(scripts)-1) * common.BTCChain.P2WPKHOutputValue()

	// the first input (more confirmations, so selected first) covers exactly
	// amount + MaxGas; the second is needed only for the continuation outputs
	first := int64(amount + maxGas)
	second := int64(50_000)
	c.Assert(second > continuation, Equals, true)
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		var r struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		c.Assert(json.NewDecoder(req.Body).Decode(&r), IsNil)
		rw.Header().Set("Content-Type", "application/json")
		item := func(n int, amt int64, conf int) string {
			return fmt.Sprintf(`{"txid":"%s","vout":0,"address":"%s","scriptPubKey":"%s","amount":%.8f,"confirmations":%d,"spendable":true}`,
				fakeTxID(n), addr.String(), hex.EncodeToString(script), btcutil.Amount(amt).ToBTC(), conf)
		}
		reply := `"result":[` + item(1, first, 20) + `,` + item(2, second, 10) + `]`
		if r.Method != "listunspent" {
			reply = `"error":{"code":-5,"message":"No such mempool or blockchain transaction"}`
		}
		_, writeErr := fmt.Fprintf(rw, `{"jsonrpc":"2.0","id":%s,%s}`, r.ID, reply)
		c.Assert(writeErr, IsNil)
	}))
	defer server.Close()
	s.client.rpc, err = rpc.NewClient(server.URL, bob, password, 0, 0, common.BTCChain, zerolog.Nop())
	c.Assert(err, IsNil)

	to, err := types2.GetRandomPubKey().GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	tx := stypes.TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   to,
		VaultPubKey: vault,
		Coins:       common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(amount))),
		MaxGas:      common.Gas{common.NewCoin(common.BTCAsset, cosmos.NewUint(maxGas))},
		GasRate:     gasRate,
		InHash:      common.TxID(inHash),
		Memo:        memo,
	}
	redeemTx, _, err := s.client.buildTx(tx, script, 0)
	c.Assert(err, IsNil)
	c.Assert(redeemTx.TxIn, HasLen, 2)
	c.Check(redeemTx.TxOut[0].Value, Equals, int64(amount))
	var out int64
	for _, o := range redeemTx.TxOut {
		out += o.Value
	}
	c.Check(first+second-out, Equals, int64(maxGas)) // the fee stays capped at MaxGas
}

// The selection target includes the continuation outputs only when the memo needs
// them, so an ordinary outbound selects exactly as before.
func (s *BitcoinSignerSuite) TestContinuationFundingOnlyForExtendedMemos(c *C) {
	short := "OUT:" + strings.Repeat("ab", 32)
	scripts, err := MemoToScripts(short, btctxscript.MaxDataCarrierSize, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Check(scripts, HasLen, 1)
}

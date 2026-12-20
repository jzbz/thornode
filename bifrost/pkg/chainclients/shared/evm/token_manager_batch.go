package evm

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	ecommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/rs/zerolog"
)

// BalanceRead is one balance read as GetBalance makes it: Addr's balance of
// Token, through the vault's Router for an ERC20 token.
type BalanceRead struct {
	Addr   string
	Token  string
	Router string
}

// BatchBalances makes the reads at height as JSON-RPC batches of at most
// batchSize reads each, instead of one round trip per read. Each element is
// the request GetBalance makes for that read, so a batching node reads the
// same values as one that reads them singly. A batchSize below 2 makes no
// batches.
//
// The result is aligned with reads. An entry is nil when no batch answered it:
// the provider refused its batch, its element failed or came back null or
// undecodable, or it was alone in the last batch. The caller reads those with
// GetBalance, so a failure ends where it did before batching, and a missing
// answer is never taken as a zero balance.
func (h *TokenManager) BatchBalances(reads []BalanceRead, height *big.Int, batchSize int) []*big.Int {
	return BalanceBatcher{Client: h.client, VaultABI: h.vaultABI, Timeout: h.requestTimeout, Logger: h.logger}.
		BatchBalances(reads, height, batchSize)
}

// BalanceBatcher makes balance reads in JSON-RPC batches. It holds only what
// the batches need, so a client without a TokenManager (the ETH client) can
// use it too.
type BalanceBatcher struct {
	Client   *ethclient.Client
	VaultABI *abi.ABI
	// Timeout bounds each batch request.
	Timeout time.Duration
	// RequireRouter leaves token reads without a router out of the batches,
	// for a client whose GetBalance refuses them (ETH), so a batched read
	// never answers one the single read would not.
	RequireRouter bool
	Logger        zerolog.Logger
}

// BatchBalances is TokenManager.BatchBalances for any client.
func (h BalanceBatcher) BatchBalances(reads []BalanceRead, height *big.Int, batchSize int) []*big.Int {
	balances := make([]*big.Int, len(reads))
	if batchSize < 2 {
		return balances
	}
	for start := 0; start < len(reads); start += batchSize {
		end := min(start+batchSize, len(reads))
		h.batchBalanceChunk(reads[start:end], height, balances[start:end])
	}
	return balances
}

// batchBalanceChunk makes reads in one batch and fills in balances (aligned
// with reads) for each read it answers.
func (h BalanceBatcher) batchBalanceChunk(reads []BalanceRead, height *big.Int, balances []*big.Int) {
	if len(reads) < 2 {
		return
	}
	block := toBlockNumArg(height)
	elems := make([]rpc.BatchElem, 0, len(reads))
	positions := make([]int, 0, len(reads))
	for i, read := range reads {
		owner := ecommon.HexToAddress(read.Addr)
		if IsNative(read.Token) {
			var result *hexutil.Big
			elems = append(elems, rpc.BatchElem{
				Method: "eth_getBalance",
				Args:   []interface{}{owner, block},
				Result: &result,
			})
			positions = append(positions, i)
			continue
		}
		if h.RequireRouter && read.Router == "" {
			continue
		}
		input, err := h.VaultABI.Pack("vaultAllowance", owner, ecommon.HexToAddress(read.Token))
		if err != nil {
			continue
		}
		router := ecommon.HexToAddress(read.Router)
		var result *hexutil.Bytes
		elems = append(elems, rpc.BatchElem{
			Method: "eth_call",
			// The call object GetBalance's CallContract sends.
			Args: []interface{}{
				map[string]interface{}{"from": owner, "to": &router, "input": hexutil.Bytes(input)},
				block,
			},
			Result: &result,
		})
		positions = append(positions, i)
	}
	if len(elems) < 2 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), h.Timeout)
	defer cancel()
	if err := h.Client.Client().BatchCallContext(ctx, elems); err != nil {
		h.Logger.Warn().Err(err).Int("reads", len(elems)).
			Msg("fail to batch balance reads, reading them one at a time")
		return
	}

	for j, elem := range elems {
		if elem.Error != nil {
			h.Logger.Debug().Err(elem.Error).Str("token", reads[positions[j]].Token).
				Msg("batched balance read failed, reading it alone")
			continue
		}
		switch result := elem.Result.(type) {
		case **hexutil.Big:
			// A null result stays nil, so the token is read alone.
			balances[positions[j]] = (*big.Int)(*result)
		case **hexutil.Bytes:
			if *result == nil {
				continue
			}
			balance, err := UnpackVaultAllowance(h.VaultABI, **result)
			if err != nil {
				h.Logger.Debug().Err(err).Str("token", reads[positions[j]].Token).
					Msg("fail to unpack batched vaultAllowance, reading it alone")
				continue
			}
			balances[positions[j]] = balance
		}
	}
}

// UnpackVaultAllowance decodes the router's vaultAllowance return value.
func UnpackVaultAllowance(vaultABI *abi.ABI, res []byte) (*big.Int, error) {
	output, err := vaultABI.Unpack("vaultAllowance", res)
	if err != nil {
		return nil, err
	}
	value, ok := abi.ConvertType(output[0], new(*big.Int)).(**big.Int)
	if !ok || value == nil {
		return nil, fmt.Errorf("dev error: unable to get big.Int")
	}
	return *value, nil
}

// toBlockNumArg encodes a block height the way go-ethereum's ethclient does,
// so a batched read asks for the same block as the matching single call:
// nil is "latest", -1 is "pending", other negatives are the named tags.
func toBlockNumArg(number *big.Int) string {
	if number == nil {
		return "latest"
	}
	if number.Sign() >= 0 {
		return hexutil.EncodeBig(number)
	}
	if number.IsInt64() {
		return rpc.BlockNumber(number.Int64()).String()
	}
	return fmt.Sprintf("<invalid %d>", number)
}

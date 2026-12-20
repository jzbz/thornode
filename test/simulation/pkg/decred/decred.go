package decred

import (
	"context"
	"fmt"
	"os"
	"strings"

	sdkmath "cosmossdk.io/math"
	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/rs/zerolog"

	dcrrpc "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/test/simulation/pkg/decred/wallet"
	. "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

const (
	defaultDCRUser     = "thorchain"
	defaultDCRPassword = "password"
	defaultDCRCertPath = "/var/data/decred/rpc.cert"
)

// Client implements LiteChainClient for Decred mocknet simulations against dcrd --regnet --txindex.
type Client struct {
	chain  common.Chain
	wallet *wallet.Wallet
}

var _ LiteChainClient = (*Client)(nil)

// NewConstructor returns a LiteChainClientConstructor wired to the given dcrd RPC host.
func NewConstructor(host string) LiteChainClientConstructor {
	return func(chain common.Chain, keys *thorclient.Keys) (LiteChainClient, error) {
		return NewClient(chain, host, keys)
	}
}

// NewClient constructs a Decred LiteChainClient backed by a pure-Go dcrd simulation wallet.
func NewClient(chain common.Chain, host string, keys *thorclient.Keys) (LiteChainClient, error) {
	if !chain.Equals(common.DCRChain) {
		return nil, fmt.Errorf("unsupported chain: %s", chain)
	}
	if keys == nil {
		return nil, fmt.Errorf("keys required for DCR simulation client")
	}

	privKey, err := keys.GetPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("failed to get DCR private key: %w", err)
	}
	dcrPriv := secp256k1.PrivKeyFromBytes(privKey.Bytes())

	user := envOrDefault("DCR_USER", defaultDCRUser)
	pass := envOrDefault("DCR_PASSWORD", defaultDCRPassword)
	certPath := envOrDefault("DCR_TLS_CERT_PATH", defaultDCRCertPath)
	if strings.HasPrefix(strings.ToLower(host), "http://") {
		certPath = ""
	}

	rpcClient, err := dcrrpc.NewClient(dcrrpc.Config{
		Host:        host,
		User:        user,
		Pass:        pass,
		TLSCertPath: certPath,
		Timeout:     wallet.DefaultRPCTimeout,
		MaxRetries:  5,
		Logger:      zerolog.Nop(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create dcrd rpc client: %w", err)
	}

	w, err := wallet.New(wallet.Config{
		RPC:          rpcClient,
		Params:       networkParams(),
		PrivKey:      dcrPriv,
		MaxMemoBytes: common.DCRChain.MaxMemoLength(),
		Logger:       zerolog.Nop(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create DCR simulation wallet: %w", err)
	}

	return &Client{
		chain:  chain,
		wallet: w,
	}, nil
}

// GetHeight returns the latest block height from dcrd.
func (c *Client) GetHeight() (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wallet.DefaultRPCTimeout)
	defer cancel()
	return c.wallet.GetHeight(ctx)
}

// GetAccount returns the DCR balance for pk (or this client's key when pk is nil).
func (c *Client) GetAccount(pk *common.PubKey) (*common.Account, error) {
	var targetAddr string
	if pk != nil && !pk.IsEmpty() {
		addr, err := pk.GetAddress(c.chain)
		if err != nil {
			return nil, fmt.Errorf("failed to derive DCR address for pubkey %s: %w", pk, err)
		}
		targetAddr = addr.String()
	}

	ctx, cancel := context.WithTimeout(context.Background(), wallet.DefaultRPCTimeout)
	defer cancel()

	atoms, err := c.wallet.GetBalance(ctx, targetAddr)
	if err != nil {
		return nil, err
	}
	return &common.Account{
		Coins: common.NewCoins(common.NewCoin(common.DCRAsset, sdkmath.NewUint(atoms))),
	}, nil
}

// SignTx builds and signs a Decred transfer with optional OP_RETURN memo.
func (c *Client) SignTx(tx SimTx) ([]byte, error) {
	if !tx.Chain.Equals(common.DCRChain) {
		return nil, fmt.Errorf("unsupported chain: %s", tx.Chain)
	}
	if !tx.Coin.Asset.Equals(common.DCRAsset) {
		return nil, fmt.Errorf("unsupported asset: %s", tx.Coin.Asset)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wallet.DefaultRPCTimeout)
	defer cancel()
	return c.wallet.SignTransfer(ctx, tx.ToAddress.String(), tx.Coin.Amount.Uint64(), tx.Memo)
}

// BroadcastTx broadcasts the signed Decred transaction bytes and returns the BLAKE-256 txid.
func (c *Client) BroadcastTx(signed []byte) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wallet.DefaultRPCTimeout)
	defer cancel()
	return c.wallet.Broadcast(ctx, signed)
}

func networkParams() *chaincfg.Params {
	switch common.CurrentChainNetwork {
	case common.MockNet:
		return chaincfg.RegNetParams()
	case common.MainNet, common.StageNet:
		return chaincfg.MainNetParams()
	default:
		return chaincfg.RegNetParams()
	}
}

func envOrDefault(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

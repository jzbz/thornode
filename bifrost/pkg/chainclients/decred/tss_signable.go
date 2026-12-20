package decred

import (
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/core"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

// TssSignable implements core.Signer backed by THORChain's secp256k1 TSS
// keysign manager. Low-S normalization, ecdsa.Verify, canonical BIP-66 DER
// encoding, and txscript.NewEngine verification are enforced unconditionally
// by core.SignAndVerifyTx.
type TssSignable struct {
	poolPubKey      common.PubKey
	tssKeyManager   tss.ThorchainKeyManager
	thorchainHeight int64
	logger          zerolog.Logger
}

var _ core.Signer = (*TssSignable)(nil)

// NewTssSignable creates a new Decred TssSignable bound to thorchainHeight.
func NewTssSignable(pubKey common.PubKey, manager tss.ThorchainKeyManager, thorchainHeight int64) (*TssSignable, error) {
	if pubKey.IsEmpty() {
		return nil, errors.New("pool public key is empty")
	}
	if manager == nil {
		return nil, errors.New("tss key manager is nil")
	}
	return &TssSignable{
		poolPubKey:      pubKey,
		tssKeyManager:   manager,
		thorchainHeight: thorchainHeight,
		logger:          log.Logger.With().Str("module", "tss_signable").Str("chain", "DCR").Logger(),
	}, nil
}

// SignECDSA signs a 32-byte Decred BLAKE-256r14 sighash via TSS and returns the
// raw 64-byte (R || S) signature for Low-S normalization and verification by core.
func (ts *TssSignable) SignECDSA(sigHash []byte) ([]byte, error) {
	ts.logger.Info().Msgf("msg to sign: %s", base64.StdEncoding.EncodeToString(sigHash))
	result, _, err := ts.tssKeyManager.RemoteSign(sigHash, common.SigningAlgoSecp256k1, ts.poolPubKey.String(), ts.thorchainHeight)
	if err != nil {
		return nil, err
	}
	if len(result) == 0 {
		return nil, tss.ErrNotSelectedForKeysign
	}
	if len(result) != 64 {
		return nil, fmt.Errorf("unexpected TSS ECDSA signature length %d (want 64)", len(result))
	}
	return result, nil
}

// CompressedPubKey returns the 33-byte compressed secp256k1 public key for the vault.
func (ts *TssSignable) CompressedPubKey() ([]byte, error) {
	cpk, err := cosmos.GetPubKeyFromBech32(cosmos.Bech32PubKeyTypeAccPub, ts.poolPubKey.String())
	if err != nil {
		return nil, fmt.Errorf("fail to parse bech32 pool pubkey %s: %w", ts.poolPubKey, err)
	}
	secpPubKey, err := codec.ToCmtPubKeyInterface(cpk)
	if err != nil {
		return nil, fmt.Errorf("%s is not a secp256k1 public key: %w", ts.poolPubKey, err)
	}
	parsed, err := secp256k1.ParsePubKey(secpPubKey.Bytes())
	if err != nil {
		return nil, fmt.Errorf("fail to parse secp256k1 pubkey: %w", err)
	}
	return parsed.SerializeCompressed(), nil
}

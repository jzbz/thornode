package decred

import (
	"errors"
	"fmt"

	cmtsecp "github.com/cometbft/cometbft/crypto/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/core"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	"gitlab.com/thorchain/thornode/v3/common"
)

// KeySignWrapper dispatches signing to the local node private key when signing
// for the node's own key, and to TSS (TssSignable) for Asgard vault keys.
type KeySignWrapper struct {
	privateKey    *secp256k1.PrivateKey
	pubKey        common.PubKey
	tssKeyManager tss.ThorchainKeyManager
	logger        zerolog.Logger
}

func getDCRPrivateKey(key cryptotypes.PrivKey) (*secp256k1.PrivateKey, error) {
	if key == nil || len(key.Bytes()) != 32 {
		return nil, errors.New("invalid 32-byte secp256k1 private key")
	}
	return secp256k1.PrivKeyFromBytes(key.Bytes()), nil
}

// NewKeySignWrapper creates a KeySignWrapper for Decred.
func NewKeySignWrapper(privateKey *secp256k1.PrivateKey, tssKeyManager tss.ThorchainKeyManager) (*KeySignWrapper, error) {
	if privateKey == nil {
		return nil, errors.New("private key is nil")
	}
	pubKey, err := getBech32AccountPubKey(privateKey)
	if err != nil {
		return nil, fmt.Errorf("fail to derive bech32 pubkey: %w", err)
	}
	return &KeySignWrapper{
		privateKey:    privateKey,
		pubKey:        pubKey,
		tssKeyManager: tssKeyManager,
		logger:        log.With().Str("module", "keysign_wrapper").Str("chain", "DCR").Logger(),
	}, nil
}

func getBech32AccountPubKey(key *secp256k1.PrivateKey) (common.PubKey, error) {
	buf := key.PubKey().SerializeCompressed()
	pk := cmtsecp.PubKey(buf)
	return common.NewPubKeyFromCrypto(pk)
}

// GetSignable returns a core.Signer for poolPubKey bound to thorchainHeight.
func (w *KeySignWrapper) GetSignable(poolPubKey common.PubKey, thorchainHeight int64) (core.Signer, error) {
	if w.pubKey.Equals(poolPubKey) {
		return &core.PrivateKeySigner{PrivKey: w.privateKey}, nil
	}
	return NewTssSignable(poolPubKey, w.tssKeyManager, thorchainHeight)
}

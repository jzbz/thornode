package evm

import (
	"math/big"
	"sync/atomic"
	"testing"

	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	etypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"

	sharedevm "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/common"
)

// Each replacement bids more for the same pending nonce.
type replacementRPC struct{ price atomic.Uint64 }

func (*replacementRPC) GetTransactionCount(eth.Address, string) hexutil.Uint64 { return 7 }
func (r *replacementRPC) GasPrice() hexutil.Uint64                             { return hexutil.Uint64(r.price.Add(10)) }

func TestEarlierCancelWinsBeforeReschedule(t *testing.T) {
	server := rpc.NewServer()
	defer server.Stop()
	require.NoError(t, server.RegisterName("eth", &replacementRPC{}))
	client := &Client{rpc: ethclient.NewClient(rpc.DialInProc(server)), signer: etypes.NewEIP155Signer(big.NewInt(1337))}
	defer client.rpc.Close()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	client.privKey = key
	vault := crypto.PubkeyToAddress(key.PublicKey)
	client.address = common.Address(vault.Hex())
	sign := func(to eth.Address, value int64) *etypes.Transaction {
		raw, signErr := client.signTx(&etypes.LegacyTx{To: &to, Gas: 21000, Value: big.NewInt(value)})
		require.NoError(t, signErr)
		tx := new(etypes.Transaction)
		require.NoError(t, tx.UnmarshalJSON(raw))
		return tx
	}
	payment := sign(eth.HexToAddress("0x1234"), 42)
	original := payment.Hash().Hex()
	first, second := sign(vault, 0), sign(vault, 0)
	require.NotEqual(t, first.Hash(), second.Hash())
	// A replacement from a second vault must survive the old vault's
	// delayed automatic and finalized callbacks, even in reverse order.
	nextKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	client.privKey = nextKey
	nextVault := crypto.PubkeyToAddress(nextKey.PublicKey)
	client.address = common.Address(nextVault.Hex())
	next := sign(*payment.To(), payment.Value().Int64())
	nextCancel := sign(nextVault, 0)
	require.Equal(t, next.Nonce(), nextCancel.Nonce())
	for _, newerFirst := range []bool{false, true} {
		// Each run has its own reverse indexes and receipt gate.
		db, err := leveldb.Open(storage.NewMemStorage(), nil)
		require.NoError(t, err)
		defer db.Close()
		cache, err := signercache.NewSignerCacheManager(db)
		require.NoError(t, err)
		require.NoError(t, cache.SetSignedWithExpiry("out", "vault", original, 1))
		for _, cancel := range []*etypes.Transaction{first, second} {
			require.Equal(t, payment.Nonce(), cancel.Nonce())
			recorded, recordErr := cache.RecordCancelIfCurrent("out", "vault", original, cancel.Hash().Hex(), 1)
			require.NoError(t, recordErr)
			require.True(t, recorded)
		}
		// Replaying persisted payment bytes and receiving an automatic observation
		// must leave the mined cancel eligible to release the now-permanent guard.
		require.NoError(t, cache.SetSignedWithExpiry("out", "vault", original, 2))
		require.NoError(t, cache.RecordPermanentIfCompatible("out", "vault", original))
		check, err := cache.SignTxCacheCheck("out", nil, nil)
		require.NoError(t, err)
		require.Equal(t, signercache.PhaseFresh, check.Phase)
		block := etypes.NewBlockWithHeader(&etypes.Header{}).WithBody(etypes.Body{Transactions: []*etypes.Transaction{first}})
		require.True(t, sharedevm.BlockMayHaveSignedTx(block, cache))
		cache.RemoveSigned(first.Hash().Hex())
		check, err = cache.SignTxCacheCheck("out", nil, nil)
		require.NoError(t, err)
		require.False(t, check.SkipSign)
		nextID := next.Hash().Hex()
		require.NoError(t, cache.SetSignedWithExpiry("out", "next-vault", nextID, 2))
		cache.RemoveSigned(second.Hash().Hex())
		cache.RemoveSigned(original)
		owner, ownerErr := cache.GetTransactionHash("out")
		require.NoError(t, ownerErr)
		require.Equal(t, nextID, owner)
		recorded, recordErr := cache.RecordCancelIfCurrent("out", "next-vault", nextID, nextCancel.Hash().Hex(), 2)
		require.NoError(t, recordErr)
		require.True(t, recorded)
		if newerFirst {
			require.NoError(t, cache.RecordPermanentIfCompatible("out", "next-vault", nextID))
		}
		for range 2 {
			require.NoError(t, cache.RecordPermanentIfCompatible("out", "vault", original))
			require.NoError(t, cache.RecordPermanentIfCompatible("out", "next-vault", nextID))
			for _, hash := range []string{original, second.Hash().Hex(), nextID, nextCancel.Hash().Hex()} {
				cache.RemoveSigned(hash)
				held, checkErr := cache.SignTxCacheCheck("out", nil, nil)
				require.NoError(t, checkErr)
				require.True(t, held.SkipSign)
				require.Equal(t, signercache.PhaseUnresolvedHold, held.Phase)
			}
			require.True(t, cache.MayHaveSignedTx(nextCancel.Hash().Hex()))
			require.True(t, cache.MayHaveSignedTx(nextID))
		}
	}
}

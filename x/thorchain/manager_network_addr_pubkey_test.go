package thorchain

import (
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
)

type NetworkMgrAddrPubKeySuite struct{}

var _ = Suite(&NetworkMgrAddrPubKeySuite{})

func (s *NetworkMgrAddrPubKeySuite) TestRotateVaultCreatesAddressMappings(c *C) {
	ctx, mgr := setupManagerForTest(c)
	vm := newNetworkMgr(mgr.Keeper(), NewTxStoreDummy(), mgr.EventMgr())

	// Create a vault with multiple chains
	pubKey := GetRandomPubKey()
	pubKeyEddsa := GetRandomEd25519PubKey()
	chains := []string{common.BTCChain.String(), common.ETHChain.String(), common.THORChain.String(), common.SOLChain.String()}

	vault := NewVaultV2(ctx.BlockHeight(), InitVault, AsgardVault, pubKey, chains, nil, pubKeyEddsa)
	vault.Membership = []string{pubKey.String()}

	// Verify no address mappings exist before rotation
	for _, chainStr := range chains {
		chain, err := common.NewChain(chainStr)
		c.Assert(err, IsNil)

		// Check the pubkey matching the chain's signing algorithm
		pk := pubKey
		if chain.GetSigningAlgo() == common.SigningAlgoEd25519 {
			pk = pubKeyEddsa
		}
		addr, err := pk.GetAddress(chain)
		c.Assert(err, IsNil)
		result, err := mgr.Keeper().GetAddrPubKey(ctx, addr)
		c.Assert(err, IsNil)
		c.Assert(result, Equals, common.EmptyPubKey)
	}

	// Rotate the vault (this should create address mappings)
	rotateErr := vm.RotateVault(ctx, vault)
	c.Assert(rotateErr, IsNil)

	// Verify address mappings were created after rotation
	for _, chainStr := range chains {
		chain, err := common.NewChain(chainStr)
		c.Assert(err, IsNil)

		// Check the mapping uses the pubkey matching the chain's signing algorithm
		pk := pubKey
		if chain.GetSigningAlgo() == common.SigningAlgoEd25519 {
			pk = pubKeyEddsa
		}
		addr, err := pk.GetAddress(chain)
		c.Assert(err, IsNil)
		result, err := mgr.Keeper().GetAddrPubKey(ctx, addr)
		c.Assert(err, IsNil)
		c.Assert(result, Equals, pk)
	}

	// Verify the vault status was updated to Active
	savedVault, err := mgr.Keeper().GetVault(ctx, pubKey)
	c.Assert(err, IsNil)
	c.Assert(savedVault.Status, Equals, ActiveVault)
}

func (s *NetworkMgrAddrPubKeySuite) TestRotateVaultHandlesInvalidChains(c *C) {
	ctx, mgr := setupManagerForTest(c)
	vm := newNetworkMgr(mgr.Keeper(), NewTxStoreDummy(), mgr.EventMgr())

	// Create a vault with an invalid chain
	pubKey := GetRandomPubKey()
	chains := []string{"INVALID_CHAIN", common.BTCChain.String()}

	vault := NewVaultV2(ctx.BlockHeight(), InitVault, AsgardVault, pubKey, chains, nil, common.EmptyPubKey)
	vault.Membership = []string{pubKey.String()}

	// Rotate the vault (should handle invalid chain gracefully)
	err := vm.RotateVault(ctx, vault)
	c.Assert(err, IsNil)

	// Verify valid chain mapping was still created
	chain, err := common.NewChain(common.BTCChain.String())
	c.Assert(err, IsNil)
	addr, err := pubKey.GetAddress(chain)
	c.Assert(err, IsNil)
	result, err := mgr.Keeper().GetAddrPubKey(ctx, addr)
	c.Assert(err, IsNil)
	c.Assert(result, Equals, pubKey)

	// Verify the vault status was updated to Active
	savedVault, err := mgr.Keeper().GetVault(ctx, pubKey)
	c.Assert(err, IsNil)
	c.Assert(savedVault.Status, Equals, ActiveVault)
}

// A single-validator genesis bootstraps its Asgard vault directly in
// processGenesisSetup; that vault must be indexed like any other.
func (s *NetworkMgrAddrPubKeySuite) TestSingleValidatorGenesisIndexesBootstrapVault(c *C) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(genesisBlockHeight)
	vm := newNetworkMgr(mgr.Keeper(), mgr.TxOutStore(), mgr.EventMgr())

	na := GetRandomValidatorNode(NodeActive)
	na.PubKeySet.Ed25519 = GetRandomEd25519PubKey()
	c.Assert(mgr.Keeper().SetNodeAccount(ctx, na), IsNil)
	c.Assert(vm.processGenesisSetup(ctx), IsNil)

	vaults, err := mgr.Keeper().GetAsgardVaults(ctx)
	c.Assert(err, IsNil)
	c.Assert(vaults, HasLen, 1)

	for _, chain := range []common.Chain{common.BTCChain, common.ETHChain, common.SOLChain, common.ZECChain} {
		pk, err := vaults[0].AlgoPubKey(chain)
		c.Assert(err, IsNil)
		c.Assert(pk.IsEmpty(), Equals, false, Commentf("%s", chain))
		addr, err := pk.GetAddress(chain)
		c.Assert(err, IsNil)
		result, err := mgr.Keeper().GetAddrPubKey(ctx, addr)
		c.Assert(err, IsNil)
		c.Check(result, Equals, pk, Commentf("%s", chain))
	}
}

// addr_pk/ is not part of the genesis export, so InitGenesis rebuilds the
// mappings for every imported vault.
func (s *NetworkMgrAddrPubKeySuite) TestInitGenesisIndexesImportedVaults(c *C) {
	SetupConfigForTest()
	srcCtx, srcMgr := setupManagerForTest(c)

	pubKey := GetRandomPubKey()
	pubKeyEddsa := GetRandomEd25519PubKey()
	chains := common.Chains{common.THORChain, common.BTCChain, common.ETHChain, common.SOLChain}.Strings()
	active := NewVaultV2(srcCtx.BlockHeight(), ActiveVault, AsgardVault, pubKey, chains, nil, pubKeyEddsa)
	c.Assert(srcMgr.Keeper().SetVault(srcCtx, active), IsNil)
	retiring := GetRandomVault()
	retiring.Status = RetiringVault
	c.Assert(srcMgr.Keeper().SetVault(srcCtx, retiring), IsNil)

	exported := ExportGenesis(srcCtx, srcMgr.Keeper())

	dstCtx, dstMgr := setupManagerForTest(c)
	InitGenesis(dstCtx, dstMgr.Keeper(), exported)

	checked := 0
	for _, vault := range []Vault{active, retiring} {
		for _, chain := range vault.GetChains() {
			pk, err := vault.AlgoPubKey(chain)
			if err != nil || pk.IsEmpty() {
				continue
			}
			addr, err := pk.GetAddress(chain)
			c.Assert(err, IsNil)
			result, err := dstMgr.Keeper().GetAddrPubKey(dstCtx, addr)
			c.Assert(err, IsNil)
			c.Check(result, Equals, pk, Commentf("%s %s", vault.Status, chain))
			checked++
		}
	}
	c.Assert(checked >= 5, Equals, true)
}

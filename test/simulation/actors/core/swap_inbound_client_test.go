package core

import (
	"errors"
	rand "math/rand/v2"
	"reflect"
	"runtime"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"

	"gitlab.com/thorchain/thornode/v3/common"
	simcosmos "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/cosmos"
	simtypes "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

// TestGaiaLiquidBundleSwapActorWrapsWithLiquidBundle checks the actor the Swaps
// suite schedules: it must sign its inbound through simcosmos.WithLiquidBundle.
// Without the wrapper the simulated swap still completes, with a lone MsgSend,
// so neither the simulation nor the suite's name check would notice.
func TestGaiaLiquidBundleSwapActorWrapsWithLiquidBundle(t *testing.T) {
	actor := newGaiaLiquidBundleSwapActor(common.ETHAsset, rand.New(rand.NewPCG(15, 16)))
	if actor.wrapClient == nil {
		t.Fatal("expected the actor to wrap its inbound client")
	}
	got := reflect.ValueOf(actor.wrapClient).Pointer()
	if want := reflect.ValueOf(simcosmos.WithLiquidBundle).Pointer(); got != want {
		t.Fatalf("expected simcosmos.WithLiquidBundle, got %s", runtime.FuncForPC(got).Name())
	}
	if !actor.from.Equals(common.ATOMAsset) || !actor.requireOutbound {
		t.Fatalf("expected a required swap from GAIA.ATOM, got from %s, requireOutbound %t", actor.from, actor.requireOutbound)
	}
}

// TestGaiaLiquidBundleSendSwapSignsThroughTheWrapper runs the scheduled actor's
// sendSwap with a user whose GAIA client is not a simulation Cosmos client.
// WithLiquidBundle refuses such a client, so the send must finish with that
// error. A sendSwap that signed with the user's client directly would carry on
// instead.
func TestGaiaLiquidBundleSendSwapSignsThroughTheWrapper(t *testing.T) {
	actor := newGaiaLiquidBundleSwapActor(common.ETHAsset, rand.New(rand.NewPCG(17, 18)))
	user := newTestSwapUser(t, "atom-user", common.ATOMAsset, sdkmath.NewUint(100), common.ETHAsset, sdkmath.ZeroUint())
	if !user.Acquire() {
		t.Fatal("test user was already locked")
	}
	actor.user = user
	t.Cleanup(func() {
		if actor.user != nil {
			actor.releaseUserSelection()
		}
	})
	actor.getInboundAddress = func(common.Chain) (common.Address, *common.Address, error) {
		return common.Address("inbound-address"), nil, nil
	}

	result := actor.sendSwap(&simtypes.OpConfig{})
	if !result.Finish || result.Continue {
		t.Fatalf("expected the send to finish on the wrapper's refusal, got %+v", result)
	}
	if result.Error == nil || !strings.Contains(result.Error.Error(), "liquid bundle requires a GAIA client") {
		t.Fatalf("expected WithLiquidBundle's refusal, got %v", result.Error)
	}
	if user.IsLocked() {
		t.Fatal("expected the user to be released")
	}
}

// recordingLiteChainClient records what is signed and broadcast through it.
type recordingLiteChainClient struct {
	testSwapLiteChainClient
	signed    []simtypes.SimTx
	broadcast [][]byte
}

func (r *recordingLiteChainClient) SignTx(tx simtypes.SimTx) ([]byte, error) {
	r.signed = append(r.signed, tx)
	return []byte("signed by the wrapped client"), nil
}

func (r *recordingLiteChainClient) BroadcastTx(signed []byte) (string, error) {
	r.broadcast = append(r.broadcast, signed)
	return "wrapped-txid", nil
}

// TestSendSwapSignsAndBroadcastsWithTheWrappedClient checks sendSwap's success
// path: the swap is signed and broadcast by the client the wrapper returns, not
// by the user's own client.
func TestSendSwapSignsAndBroadcastsWithTheWrappedClient(t *testing.T) {
	actor := newSwapBalanceTestActor(common.ATOMAsset, common.ETHAsset, 19, 20)
	user := newTestSwapUser(t, "atom-user", common.ATOMAsset, sdkmath.NewUint(100), common.ETHAsset, sdkmath.ZeroUint())
	if !user.Acquire() {
		t.Fatal("test user was already locked")
	}
	actor.user = user
	t.Cleanup(func() {
		if actor.user != nil {
			actor.releaseUserSelection()
		}
	})
	actor.getInboundAddress = func(common.Chain) (common.Address, *common.Address, error) {
		return common.Address("inbound-address"), nil, nil
	}
	source := user.ChainClients[common.GAIAChain]
	wrapped := &recordingLiteChainClient{}
	var given simtypes.LiteChainClient
	actor.wrapClient = func(c simtypes.LiteChainClient) (simtypes.LiteChainClient, error) {
		given = c
		return wrapped, nil
	}

	result := actor.sendSwap(&simtypes.OpConfig{})
	if result.Error != nil || !result.Continue || result.Finish {
		t.Fatalf("expected the send to succeed, got %+v", result)
	}
	if given != source {
		t.Fatalf("expected the wrapper to receive the user's GAIA client, got %T", given)
	}
	if len(wrapped.signed) != 1 || len(wrapped.broadcast) != 1 {
		t.Fatalf("expected one sign and one broadcast by the wrapped client, got %d and %d", len(wrapped.signed), len(wrapped.broadcast))
	}
	if tx := wrapped.signed[0]; !tx.Chain.Equals(common.GAIAChain) || tx.ToAddress != "inbound-address" {
		t.Fatalf("expected the swap to GAIA's inbound address, got %+v", tx)
	}
	if got := string(wrapped.broadcast[0]); got != "signed by the wrapped client" {
		t.Fatalf("expected the wrapped client's signed bytes to be broadcast, got %q", got)
	}
	if actor.swapTxID != "wrapped-txid" {
		t.Fatalf("expected the wrapped client's txid, got %q", actor.swapTxID)
	}
}

// TestInboundClientWrapsTheSourceClient checks the client that signs the
// inbound: without a wrapper it is the user's client for the source chain, and
// with one the wrapper receives that client and its result is used.
func TestInboundClientWrapsTheSourceClient(t *testing.T) {
	actor := newSwapBalanceTestActor(common.ATOMAsset, common.ETHAsset, 11, 12)
	user := newTestSwapUser(t, "atom-user", common.ATOMAsset, sdkmath.NewUint(100), common.ETHAsset, sdkmath.ZeroUint())
	actor.user = user
	source := user.ChainClients[common.GAIAChain]

	client, err := actor.inboundClient()
	if err != nil {
		t.Fatalf("inbound client without a wrapper: %v", err)
	}
	if client != source {
		t.Fatalf("expected the user's GAIA client, got %T", client)
	}

	wrapped := &testSwapLiteChainClient{}
	var given simtypes.LiteChainClient
	actor.wrapClient = func(c simtypes.LiteChainClient) (simtypes.LiteChainClient, error) {
		given = c
		return wrapped, nil
	}
	client, err = actor.inboundClient()
	if err != nil {
		t.Fatalf("inbound client with a wrapper: %v", err)
	}
	if given != source {
		t.Fatalf("expected the wrapper to receive the user's GAIA client, got %T", given)
	}
	if client != wrapped {
		t.Fatalf("expected the wrapped client, got %T", client)
	}
}

// TestInboundClientWrapErrorFinishesActor checks the failure path: a wrapper
// that fails is a configuration error, so the actor finishes with that error
// and releases the user instead of retrying with it until it times out.
func TestInboundClientWrapErrorFinishesActor(t *testing.T) {
	actor := newSwapBalanceTestActor(common.ATOMAsset, common.ETHAsset, 13, 14)
	user := newTestSwapUser(t, "atom-user", common.ATOMAsset, sdkmath.NewUint(100), common.ETHAsset, sdkmath.ZeroUint())
	if !user.Acquire() {
		t.Fatal("test user was already locked")
	}
	actor.user = user
	t.Cleanup(func() {
		if actor.user != nil {
			actor.releaseUserSelection()
		}
	})

	cause := errors.New("liquid bundle requires a GAIA client")
	actor.wrapClient = func(simtypes.LiteChainClient) (simtypes.LiteChainClient, error) {
		return nil, cause
	}

	_, err := actor.inboundClient()
	if !errors.Is(err, cause) {
		t.Fatalf("expected the wrap error, got %v", err)
	}

	result := actor.finishOnClientConfigError(err)
	if !result.Finish || result.Continue {
		t.Fatalf("expected the actor to finish, got %+v", result)
	}
	if !errors.Is(result.Error, cause) {
		t.Fatalf("expected the wrap error in the result, got %v", result.Error)
	}
	if actor.user != nil {
		t.Fatal("expected the user selection to be cleared")
	}
	if user.IsLocked() {
		t.Fatal("expected the user to be released")
	}
}

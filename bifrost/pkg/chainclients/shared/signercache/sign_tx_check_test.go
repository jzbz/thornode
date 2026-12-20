package signercache

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	. "gopkg.in/check.v1"
)

type SignTxCheckSuite struct{}

var _ = Suite(&SignTxCheckSuite{})

const (
	testCacheHash = "cache-hash-abc"
	testSig       = "broadcast-sig-xyz"
)

// constVerifyFn returns a VerifyOnChainFunc that always reports `result`.
// The wrapper records the sig it was called with so tests can assert call
// arguments and counts.
type recordingVerify struct {
	result LookupResult
	calls  []string
}

func (r *recordingVerify) fn(sig string) LookupResult {
	r.calls = append(r.calls, sig)
	return r.result
}

// failingVerify returns a VerifyOnChainFunc that fails the test if invoked.
// Used by branches where verification must NOT be reached (no entry, fresh,
// expired+gateOff, expired+gateOn+noSig).
func failingVerify(c *C) VerifyOnChainFunc {
	return func(sig string) LookupResult {
		c.Fatalf("verifyFn must not be called, was called with sig=%q", sig)
		return LookupAmbiguous
	}
}

// gateOn / gateOff are GateFunc helpers. gateOn also records call count so
// tests can assert lazy evaluation (the gate must NOT be called when there's
// no cache entry or the cache is fresh).
func gateOn() bool  { return true }
func gateOff() bool { return false }

// recordingGate counts invocations so a test can pin lazy evaluation.
type recordingGate struct {
	enabled bool
	calls   int
}

func (g *recordingGate) fn() bool {
	g.calls++
	return g.enabled
}

func makeManager(c *C, signed, expired bool, sig string) (*CacheManager, *leveldb.DB) {
	db := newTestDB(c)
	cm, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	if signed {
		expiry := time.Now().Add(time.Hour).UnixMilli()
		if expired {
			expiry = 1
		}
		c.Assert(cm.SetSignedWithExpiry(testCacheHash, "vault", sig, expiry), IsNil)
	}
	return cm, db
}

// PhaseNoEntry: HasSignedWithExpiry returns (false, _) → caller proceeds with
// signing; verifyFn must not be invoked; cache must not be touched.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseNoEntry(c *C) {
	cm, db := makeManager(c, false, false, "")
	defer db.Close()

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, false)
	c.Assert(got.Phase, Equals, PhaseNoEntry)
	c.Assert(got.Sig, Equals, "")
	c.Assert(cm.HasSigned(testCacheHash), Equals, false)
}

// PhaseFresh: HasSignedWithExpiry returns (true, false) → cache valid, skip
// signing without consulting the chain.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseFresh(c *C) {
	cm, db := makeManager(c, true, false, testSig)
	defer db.Close()

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, true)
	c.Assert(got.Phase, Equals, PhaseFresh)
	c.Assert(got.Sig, Equals, "")
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
}

// PhaseExpiredGateOff: HasSignedWithExpiry returns (true, true) but the
// operational gate is off → respect cache without consulting the chain.
// This is the default safety posture for chains that haven't enabled the
// SkipSignerCache mimir.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseExpiredGateOff(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOff, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, true)
	c.Assert(got.Phase, Equals, PhaseExpiredGateOff)
	c.Assert(got.Sig, Equals, "")
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
}

// PhaseExpiredNoSig: cache expired, gate enabled, but no recorded broadcast
// hash → cannot verify on chain, must respect cache (fail-closed).
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseExpiredNoSig(c *C) {
	cm, db := makeManager(c, true, true, "")
	defer db.Close()
	// The separate forward map identifies the owner even without an embedded hash.
	c.Assert(db.Put([]byte(txOutMapPrefix+testCacheHash), []byte(testSig), nil), IsNil)

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, true)
	c.Assert(got.Phase, Equals, PhaseExpiredNoSig)
	c.Assert(got.Sig, Equals, "")
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
}

// PhaseVerifiedFound: chain reports the recorded broadcast is on chain →
// respect cache (re-signing would double-spend).
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseVerifiedFound(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()
	verify := &recordingVerify{result: LookupFound}

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, verify.fn)
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, true)
	c.Assert(got.Phase, Equals, PhaseVerifiedFound)
	c.Assert(got.Sig, Equals, testSig)
	c.Assert(verify.calls, DeepEquals, []string{testSig})
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
}

// PhaseVerifiedAmbiguous: verification could not confirm absence (RPC error,
// ambiguous response) → respect cache (fail-closed). This is the bug class
// the safety invariant is designed to prevent: a transient RPC error must
// never be treated as evidence of absence.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseVerifiedAmbiguous(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()
	verify := &recordingVerify{result: LookupAmbiguous}

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, verify.fn)
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, true)
	c.Assert(got.Phase, Equals, PhaseVerifiedAmbiguous)
	c.Assert(got.Sig, Equals, testSig)
	c.Assert(verify.calls, DeepEquals, []string{testSig})
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
}

// A verified miss releases the entry and its broadcast reverse key.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseVerifiedAbsentCleared(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()
	verify := &recordingVerify{result: LookupNotFound}

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, verify.fn)
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, false)
	c.Assert(got.Phase, Equals, PhaseVerifiedAbsentCleared)
	c.Assert(got.Sig, Equals, testSig)
	c.Assert(verify.calls, DeepEquals, []string{testSig})
	c.Assert(cm.HasSigned(testCacheHash), Equals, false)
	c.Assert(cm.MayHaveSignedTx(testSig), Equals, false)
}

// Final failure is distinct from absence: retaining the failed broadcast lets
// the caller reject its checkpoint again if construction fails or it restarts.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_PhaseVerifiedFailed(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()
	verify := &recordingVerify{result: LookupFailed}

	for i := 0; i < 2; i++ {
		got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, verify.fn)
		c.Assert(err, IsNil)

		c.Assert(got.SkipSign, Equals, false)
		c.Assert(got.Phase, Equals, PhaseVerifiedFailed)
		c.Assert(got.Sig, Equals, testSig)
		c.Assert(got.Noteworthy(), Equals, true)
		c.Assert(cm.HasSigned(testCacheHash), Equals, true)
	}
	c.Assert(verify.calls, DeepEquals, []string{testSig, testSig})
}

func (s *SignTxCheckSuite) TestSignTxCacheCheck_UnknownLookupRetainsCache(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()
	verify := &recordingVerify{result: LookupResult(999)}

	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, verify.fn)
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, true)
	c.Assert(got.Phase, Equals, PhaseVerifiedAmbiguous)
	c.Assert(got.Sig, Equals, testSig)
	c.Assert(verify.calls, DeepEquals, []string{testSig})
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
}

// Plain entries invoke verifyFn at most once per call. Tests above already enforce
// "at least once" via DeepEquals; this guards against a future refactor
// adding redundant lookups (e.g. retry loops).
func (s *SignTxCheckSuite) TestSignTxCacheCheck_VerifyCalledExactlyOnce(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()
	verify := &recordingVerify{result: LookupFound}

	_, err := cm.SignTxCacheCheck(testCacheHash, gateOn, verify.fn)
	c.Assert(err, IsNil)

	c.Assert(len(verify.calls), Equals, 1)
}

// Lazy evaluation: gateFn must NOT be called when there is no cache entry
// or the cache is fresh. This pins the perf/correctness invariant — chain
// clients pass closures that hit thornode's mimir endpoint on every call,
// so an eager invocation would double thornode's mimir load on every SignTx.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_GateFnLazyOnNoEntry(c *C) {
	cm, db := makeManager(c, false, false, "")
	defer db.Close()
	gate := &recordingGate{enabled: true}

	_, err := cm.SignTxCacheCheck(testCacheHash, gate.fn, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(gate.calls, Equals, 0) // never called when no entry
}

func (s *SignTxCheckSuite) TestSignTxCacheCheck_GateFnLazyOnFresh(c *C) {
	cm, db := makeManager(c, true, false, testSig)
	defer db.Close()
	gate := &recordingGate{enabled: true}

	_, err := cm.SignTxCacheCheck(testCacheHash, gate.fn, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(gate.calls, Equals, 0) // never called when cache fresh
}

// gateFn IS called when the cache is expired and we need a decision.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_GateFnCalledOnExpired(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()
	gate := &recordingGate{enabled: false} // gate-off, but still must be consulted

	_, err := cm.SignTxCacheCheck(testCacheHash, gate.fn, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(gate.calls, Equals, 1)
}

// nil gateFn is treated as gate-off (defensive). Avoids panic if a chain
// client forgets to pass a closure.
func (s *SignTxCheckSuite) TestSignTxCacheCheck_NilGateFnTreatedAsOff(c *C) {
	cm, db := makeManager(c, true, true, testSig)
	defer db.Close()

	got, err := cm.SignTxCacheCheck(testCacheHash, nil, failingVerify(c))
	c.Assert(err, IsNil)

	c.Assert(got.SkipSign, Equals, true)
	c.Assert(got.Phase, Equals, PhaseExpiredGateOff)
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
}

// PhaseString returns a non-empty, distinct human-readable label for each
// phase. The strings are part of the public log surface; this asserts they
// remain stable and unique.
func (s *SignTxCheckSuite) TestCacheCheckPhaseStrings(c *C) {
	phases := []CacheCheckPhase{
		PhaseNoEntry,
		PhaseFresh,
		PhaseExpiredGateOff,
		PhaseExpiredNoSig,
		PhaseVerifiedFound,
		PhaseVerifiedAmbiguous,
		PhaseVerifiedAbsentCleared,
		PhaseVerifiedFailed, PhaseStoreError, PhaseUnresolvedHold,
	}
	seen := map[string]bool{}
	for _, p := range phases {
		s := p.String()
		c.Assert(s, Not(Equals), "")
		c.Assert(s, Not(Equals), "unknown phase")
		c.Assert(seen[s], Equals, false)
		seen[s] = true
	}
}

// Unrecognized phase value falls through to "unknown phase".
func (s *SignTxCheckSuite) TestCacheCheckPhaseStringUnknown(c *C) {
	c.Assert(CacheCheckPhase(999).String(), Equals, "unknown phase")
}

func (s *SignTxCheckSuite) TestCacheCheckNoteworthy(c *C) {
	for _, phase := range []CacheCheckPhase{
		PhaseNoEntry, PhaseFresh, PhaseExpiredGateOff, PhaseExpiredNoSig, PhaseVerifiedFound,
	} {
		c.Assert((CacheCheck{Phase: phase}).Noteworthy(), Equals, false)
	}
	for _, phase := range []CacheCheckPhase{
		PhaseVerifiedAmbiguous, PhaseVerifiedAbsentCleared, PhaseVerifiedFailed, PhaseStoreError, PhaseUnresolvedHold,
	} {
		c.Assert((CacheCheck{Phase: phase}).Noteworthy(), Equals, true)
	}
}

func TestFailedLookupCannotAuthorizeNewerCache(t *testing.T) {
	for _, change := range []string{"renewed", "replaced expired", "observed", "removed"} {
		t.Run(change, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			verify := recordingVerify{result: LookupFailed}
			got, err := f.SignTxCacheCheck("item", gateOn, func(sig string) LookupResult {
				switch change {
				case "renewed":
					require.NoError(t, f.SetSignedWithExpiry("item", "vault", "0xa", time.Now().Add(time.Hour).UnixMilli()))
				case "replaced expired":
					require.NoError(t, f.SetSignedWithExpiry("item", "vault", "0xb", 1))
				case "observed":
					f.observe("o")
				case "removed":
					f.RemoveSigned("0xa")
				}
				return verify.fn(sig)
			})
			require.NoError(t, err)
			require.Equal(t, []string{"0xa"}, verify.calls)
			require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: "0xa"}, got)
		})
	}
}

func TestVerificationRequiresUnchangedEntry(t *testing.T) {
	for _, update := range []string{"forward", "companion", "delete companion", "prior cancels"} {
		t.Run(update, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			f.cancel("0xc", 1, true)
			signed, owner, replaced := encodeSigned(1, "0xc"), "0xc", "0xa"
			first := true
			got, err := f.SignTxCacheCheck("item", gateOn, func(string) LookupResult {
				if first {
					first = false
					switch update {
					case "forward":
						owner = "new"
						require.NoError(t, f.store.db.Put([]byte("txout-map-v1-item"), []byte(owner), nil))
					case "companion":
						replaced = "other"
						require.NoError(t, f.store.db.Put([]byte("txout-replaced-v1-item"), []byte(replaced), nil))
					case "prior cancels":
						require.NoError(t, f.store.db.Put([]byte(priorCancelsPrefix+"item"), []byte("[\"0xc1\"]"), nil))
					case "delete companion":
						replaced = ""
						require.NoError(t, f.store.db.Delete([]byte("txout-replaced-v1-item"), nil))
					}
				}
				return LookupNotFound
			})
			require.NoError(t, err)
			require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: "0xc"}, got)
			f.entry(signed, owner, replaced)
			f.key("tx-map-v6-0xc", []byte("item"))
		})
	}
}

func TestVerificationHoldsUnknownOwner(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	require.NoError(t, f.store.db.Put([]byte(txOutMapPrefix+"item"), []byte("0xb"), nil))
	verify := recordingVerify{result: LookupNotFound}

	got, err := f.SignTxCacheCheck("item", gateOn, verify.fn)
	require.NoError(t, err)

	require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseUnresolvedHold, Sig: "0xa"}, got)
	require.Empty(t, verify.calls)
	f.entry(encodeSigned(1, "0xa"), "0xb", "")
	f.key(txMapPrefix+"0xa", []byte("item"))
}

func TestPaymentChangedDuringVerification(t *testing.T) {
	for _, update := range []string{"observation", "renewal"} {
		t.Run(update, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			got, err := f.SignTxCacheCheck("item", gateOn, func(string) LookupResult {
				if update == "observation" {
					f.observe("o")
				} else {
					require.NoError(t, f.SetSignedWithExpiry("item", "vault", "0xa", 2))
				}
				return LookupNotFound
			})
			require.NoError(t, err)
			require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: "0xa"}, got)
			if update == "observation" {
				f.entry([]byte{signedConflict}, "0xa", "")
			} else {
				f.entry(encodeSigned(2, "0xa"), "0xa", "")
			}
		})
	}
}

func TestVerifiedPlainRelease(t *testing.T) {
	for _, item := range []string{"item", "other"} {
		t.Run(item, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			require.NoError(t, f.SetSignedWithExpiry(item, "vault", "0xa", 1))
			verify := recordingVerify{result: LookupNotFound}
			got, err := f.SignTxCacheCheck("item", gateOn, verify.fn)
			require.NoError(t, err)
			require.Equal(t, []string{"0xa"}, verify.calls)
			require.Equal(t, CacheCheck{SkipSign: false, Phase: PhaseVerifiedAbsentCleared, Sig: "0xa"}, got)
			f.entry(nil, "", "")
			if item == "item" {
				f.key("tx-map-v6-0xa", nil)
			} else {
				f.key("tx-map-v6-0xa", []byte(item))
			}
		})
	}
}

func TestVerifyCancelPair(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []LookupResult
		calls   []string
		want    CacheCheck
	}{
		{"payment found", []LookupResult{LookupFound}, []string{"0xa"}, CacheCheck{SkipSign: true, Phase: PhaseVerifiedFound, Sig: "0xa"}},
		{"payment ambiguous", []LookupResult{LookupAmbiguous}, []string{"0xa"}, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: "0xa"}},
		{"payment unknown", []LookupResult{99}, []string{"0xa"}, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: "0xa"}},
		{"cancel found", []LookupResult{LookupFailed, LookupFound}, []string{"0xa", "0xc"}, CacheCheck{SkipSign: true, Phase: PhaseVerifiedFound, Sig: "0xc"}},
		{"payment reappears", []LookupResult{LookupNotFound, LookupNotFound, LookupFound}, []string{"0xa", "0xc", "0xa"}, CacheCheck{SkipSign: true, Phase: PhaseVerifiedFound, Sig: "0xa"}},
		{"both absent", []LookupResult{LookupNotFound, LookupNotFound, LookupNotFound}, []string{"0xa", "0xc", "0xa"}, CacheCheck{SkipSign: false, Phase: PhaseVerifiedAbsentCleared, Sig: "0xc"}},
		{"cancel failed", []LookupResult{LookupNotFound, LookupFailed, LookupFailed}, []string{"0xa", "0xc", "0xa"}, CacheCheck{SkipSign: false, Phase: PhaseVerifiedFailed, Sig: "0xc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			f.cancel("0xc", 1, true)
			var calls []string
			got, err := f.SignTxCacheCheck("item", gateOn, func(hash string) LookupResult {
				require.Less(t, len(calls), len(tc.results))
				calls = append(calls, hash)
				return tc.results[len(calls)-1]
			})
			require.NoError(t, err)
			require.Equal(t, tc.calls, calls)
			require.Equal(t, tc.want, got)
			if got.Phase == PhaseVerifiedAbsentCleared {
				f.entry(nil, "", "")
				f.key("tx-map-v6-0xc", nil)
			} else {
				f.entry(encodeSigned(1, "0xc"), "0xc", "0xa")
			}
			f.key("tx-map-v6-0xa", []byte("item"))
		})
	}
}

func TestVerifySameHashCompanionOnce(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	require.NoError(t, f.store.db.Put([]byte("txout-replaced-v1-item"), []byte("A"), nil))
	verify := recordingVerify{result: LookupNotFound}
	got, err := f.SignTxCacheCheck("item", gateOn, verify.fn)
	require.NoError(t, err)
	require.Equal(t, []string{"0xa"}, verify.calls)
	require.Equal(t, CacheCheck{SkipSign: false, Phase: PhaseVerifiedAbsentCleared, Sig: "0xa"}, got)
	f.entry(nil, "", "")
}

func (s *SignTxCheckSuite) TestExpiryLookupRequiresSameReceipt(c *C) {
	for _, change := range []string{"same signature renewed", "replacement", "owner changed", "removed", "finalized"} {
		cm, db := makeManager(c, true, true, testSig)
		defer db.Close()
		got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, func(sig string) LookupResult {
			c.Assert(sig, Equals, testSig)
			switch change {
			case "same signature renewed":
				// Both expiries are in the past. Checking just the hash and
				// whether it is still expired cannot distinguish them.
				c.Assert(cm.SetSignedWithExpiry(testCacheHash, "vault", testSig, 2), IsNil)
			case "replacement":
				c.Assert(cm.SetSignedWithExpiry(testCacheHash, "vault", "new", 1), IsNil)
			case "owner changed":
				// The receipt bytes still match, but the forward index no longer does.
				c.Assert(db.Put([]byte(txOutMapPrefix+testCacheHash), []byte("new"), nil), IsNil)
			case "removed":
				cm.RemoveSigned(testSig)
			case "finalized":
				c.Assert(cm.SetSigned(testCacheHash, "vault", testSig), IsNil)
			}
			return LookupNotFound
		})
		c.Assert(err, IsNil)
		c.Check(got, Equals, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: testSig}, Commentf("%s", change))
		c.Check(cm.HasSigned(testCacheHash), Equals, change != "removed")
		if change == "owner changed" {
			owner, err := db.Get([]byte(txOutMapPrefix+testCacheHash), nil)
			c.Check(err, IsNil)
			c.Check(string(owner), Equals, "new")
		}
	}
}

func (s *SignTxCheckSuite) TestExpiryLookupStorageFailures(c *C) {
	db := newTestDB(c)
	cm, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	c.Assert(cm.SetSignedWithExpiry(testCacheHash, "vault", testSig, 1), IsNil)
	c.Assert(db.SetReadOnly(), IsNil)
	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, func(string) LookupResult { return LookupNotFound })
	c.Assert(errors.Is(err, ErrSignerCacheUnavailable), Equals, true)
	c.Assert(errors.Is(err, leveldb.ErrReadOnly), Equals, true)
	c.Check(got, Equals, CacheCheck{SkipSign: true, Phase: PhaseStoreError, Sig: testSig})
	c.Assert(cm.HasSigned(testCacheHash), Equals, true)
	c.Assert(cm.MayHaveSignedTx(testSig), Equals, true)
	owner, err := cm.GetTransactionHash(testCacheHash)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, testSig)

	c.Assert(db.Close(), IsNil)
	got, err = cm.SignTxCacheCheck(testCacheHash, gateOn, failingVerify(c))
	c.Assert(errors.Is(err, ErrSignerCacheUnavailable), Equals, true)
	c.Assert(errors.Is(err, leveldb.ErrClosed), Equals, true)
	c.Check(got, Equals, CacheCheck{SkipSign: true, Phase: PhaseStoreError})
}

func (s *SignTxCheckSuite) TestExpiryLookupPreservesRemappedSignature(c *C) {
	db := newTestDB(c)
	defer db.Close()
	cm, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	c.Assert(cm.SetSignedWithExpiry(testCacheHash, "vault", testSig, 1), IsNil)
	got, err := cm.SignTxCacheCheck(testCacheHash, gateOn, func(sig string) LookupResult {
		c.Assert(cm.SetSigned("other", "vault", sig), IsNil)
		return LookupNotFound
	})
	c.Assert(err, IsNil)
	c.Assert(got, Equals, CacheCheck{Phase: PhaseVerifiedAbsentCleared, Sig: testSig})
	c.Check(cm.HasSigned(testCacheHash), Equals, false)
	c.Check(cm.HasSigned("other"), Equals, true)
	c.Check(cm.MayHaveSignedTx(testSig), Equals, true)
}

func TestVerificationStoreErrors(t *testing.T) {
	failure := errors.New("storage failed")
	for _, stage := range []string{"initial", "failed recheck", "clear read", "clear write"} {
		t.Run(stage, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			failRead := func(string) error { return failure }
			wantSig := "0xa"
			if stage == "initial" {
				f.store.beforeReadKey = failRead
				wantSig = ""
			}
			got, err := f.SignTxCacheCheck("item", gateOn, func(string) LookupResult {
				switch stage {
				case "initial":
					t.Fatal("verified an unreadable record")
				case "failed recheck":
					f.store.beforeReadKey = failRead
					return LookupFailed
				case "clear read":
					f.store.beforeReadKey = failRead
				case "clear write":
					f.store.beforeWrite = func() error { return failure }
				}
				return LookupNotFound
			})
			require.ErrorIs(t, err, ErrSignerCacheUnavailable)
			require.ErrorIs(t, err, failure)
			require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseStoreError, Sig: wantSig}, got)
			require.True(t, got.Noteworthy())
			f.entry(encodeSigned(1, "0xa"), "0xa", "")
		})
	}
}

func TestVerificationLosesOwnershipDuringGate(t *testing.T) {
	for _, result := range []LookupResult{LookupFailed, LookupNotFound} {
		f := newCacheFixture(t)
		f.record("0xa")
		got, err := f.SignTxCacheCheck("item", func() bool {
			f.observe("new")
			return true
		}, func(string) LookupResult { return result })
		require.NoError(t, err)
		require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: "0xa"}, got)
		f.entry([]byte{signedConflict}, "0xa", "")

		f = newCacheFixture(t)
		f.record("0xa")
		got, err = f.SignTxCacheCheck("item", gateOn, func(string) LookupResult {
			f.RemoveSigned("0xa")
			return result
		})
		require.NoError(t, err)
		require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: "0xa"}, got)
	}
}

func TestVerifiedFailureBoundToAcceptedReplacement(t *testing.T) {
	for _, change := range []string{"same", "renewed", "observed", "different replacement", "different item", "saved", "changed during saved lookup", "unavailable receipt", "stale proof over conflict"} {
		t.Run(change, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			check, err := f.SignTxCacheCheck("item", gateOn, func(string) LookupResult { return LookupFailed })
			require.NoError(t, err)
			proof := check.BindReplacement("0xb")
			require.NotNil(t, proof)
			require.Nil(t, check.BindReplacement("A"))
			item, replacement := "item", "0xb"
			switch change {
			case "renewed":
				require.NoError(t, f.SetSignedWithExpiry("item", "vault", "0xa", 2))
			case "observed":
				f.observe("0xa")
			case "different replacement":
				replacement = "0xd"
			case "different item":
				item = "other"
				require.NoError(t, f.SetSignedWithExpiry(item, "vault", "0xa", 1))
			case "saved", "changed during saved lookup", "unavailable receipt":
				proof = nil
			case "stale proof over conflict":
				f.observe("0xd")
			}
			calls := 0
			err = f.RecordAcceptedBroadcast(item, "vault", replacement, 3, proof, func(sig string) LookupResult {
				calls++
				require.Equal(t, "0xa", sig)
				if change == "changed during saved lookup" {
					f.observe("0xa")
				}
				if change == "unavailable receipt" {
					return LookupAmbiguous
				}
				return LookupFailed
			})
			if proof == nil {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
			if change == "same" || change == "saved" {
				require.NoError(t, err)
				f.entry(encodeSigned(3, "0xb"), "0xb", "")
				f.RemoveSigned("0xa")
				require.True(t, f.HasSigned(item))
			} else {
				require.ErrorIs(t, err, ErrSignerCacheConflict)
				_, err = f.GetTransactionHash(item)
				require.ErrorIs(t, err, ErrSignerCacheConflict)
				require.True(t, f.MayHaveSignedTx(replacement))
			}
		})
	}
}

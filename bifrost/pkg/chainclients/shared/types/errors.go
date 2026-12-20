package types

import "errors"

// ErrTxExpired means this signing attempt can no longer be mined. The signer
// must retire it without observing success or rebuilding it with a new digest;
// THORChain remains responsible for rescheduling the outbound.
var ErrTxExpired = errors.New("transaction expired")

// ErrBroadcastRejected permits a retry of the same signed bytes after an
// explicit rejection. A missing or ambiguous reply must never use it.
var ErrBroadcastRejected = errors.New("transaction submission rejected")

// ErrUnsupportedXMRDestination retires only an unsigned local XMR attempt.
// The client must first exclude durable signing claims and recoverable artifacts;
// the signer must also exclude its own checkpoints and terminal-round retries.
// It does not discharge THORChain's pending outbound obligation.
var ErrUnsupportedXMRDestination = errors.New("unsupported unsigned XMR destination")

// ErrTxPending retains a signing item and its checkpoint during normal progress,
// such as waiting for an approval to mine. It is not a signing failure.
var ErrTxPending = errors.New("transaction pending")

// ErrDurableSerializeWait retains an unsigned Solana durable-nonce outbound
// while a lower-height sibling for the same vault is still in flight. Nothing
// was signed, so it is a retain, not the item's own failure.
var ErrDurableSerializeWait = errors.New("durable-nonce serialize wait")

// ErrPrerequisiteUnreadable retains an unsigned item when a read the client
// needs before it can build the item fails, such as the Solana durable-nonce
// queue. Nothing was built or signed, so it is not the item's own failure and
// starts no failure clock.
var ErrPrerequisiteUnreadable = errors.New("signing prerequisite unreadable")

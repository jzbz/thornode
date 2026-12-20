package blockscanner

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
)

// flexWindowBridge answers the reads RollbackToLastObserved makes, the way
// THORNode does: constants are scaled to blockTimeMs, mimirs are raw reference
// blocks, and an unset mimir reads -1.
type flexWindowBridge struct {
	thorclient.ThorchainBridge
	lastObserved int64
	constants    map[string]int64
	blockTimeMs  int64
	mimirs       map[string]int64
	mimirErr     error
}

func (b flexWindowBridge) GetLastObservedInHeight(common.Chain) (int64, error) {
	return b.lastObserved, nil
}

func (b flexWindowBridge) GetConstants() (map[string]int64, error) {
	return b.constants, nil
}

func (b flexWindowBridge) GetBlockTime() (int64, constants.BlockTimeHistory, error) {
	return b.blockTimeMs, nil, nil
}

func (b flexWindowBridge) GetMimir(key string) (int64, error) {
	if b.mimirErr != nil {
		return 0, b.mimirErr // what the real bridge returns when the read fails
	}
	if v, ok := b.mimirs[key]; ok {
		return v, nil
	}
	return -1, nil
}

func (b flexWindowBridge) GetMimirWithRef(template, ref string) (int64, error) {
	return b.GetMimir(fmt.Sprintf(template, ref))
}

// A node that churns in rolls its scanner back by the observation flex window,
// a span of wall-clock time, converted to blocks of the scanned chain. THORChain
// counts the window in blocks: /thorchain/constants serves the default in blocks
// of the block time it reports, and a mimir holds reference blocks of the
// network's default block time.
func TestRollbackToLastObservedFlexWindow(t *testing.T) {
	const lastObserved = int64(100_000)
	refMs := constants.ThorchainBlockTime.Milliseconds()
	flexKey := constants.ObservationDelayFlexibility.String()
	// five chain blocks per reference block
	fastChain := time.Duration(refMs/5) * time.Millisecond
	maxConfKey := fmt.Sprintf(constants.MimirTemplateMaxConfirmations, common.BASEChain.String())
	// a block time that does not divide the window: 10 reference blocks are 9
	// blocks of it, rounded up, which is longer than the 10 reference blocks
	unevenMs := refMs * 7 / 6
	unevenBlocks := constants.ScaleDuration(10, refMs, unevenMs)
	unevenWant := unevenBlocks * unevenMs / fastChain.Milliseconds()
	if unevenBlocks*unevenMs == 10*refMs {
		t.Fatalf("block time %dms must not divide the window evenly", unevenMs)
	}

	for _, tc := range []struct {
		name        string
		chainBlock  time.Duration
		constants   map[string]int64
		blockTimeMs int64
		mimirs      map[string]int64
		mimirErr    error
		wantBlocks  int64
	}{
		{
			name:        "default window at the default block time",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 10},
			blockTimeMs: refMs,
			wantBlocks:  50,
		},
		{
			name:        "a mimir replaces the default",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 10},
			blockTimeMs: refMs,
			mimirs:      map[string]int64{flexKey: 20},
			wantBlocks:  100,
		},
		{
			// 10 reference blocks are served as 20 blocks of half the block time
			name:        "the default is served in blocks of the current block time",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 20},
			blockTimeMs: refMs / 2,
			wantBlocks:  50,
		},
		{
			name:        "a mimir stays in reference blocks at another block time",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 20},
			blockTimeMs: refMs / 2,
			mimirs:      map[string]int64{flexKey: 20},
			wantBlocks:  100,
		},
		{
			name:        "the default at a block time that does not divide the window",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: unevenBlocks},
			blockTimeMs: unevenMs,
			wantBlocks:  unevenWant,
		},
		{
			// THORChain rounds a mimir up to whole blocks as it does the default
			name:        "a mimir equal to the default gives the same window there",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: unevenBlocks},
			blockTimeMs: unevenMs,
			mimirs:      map[string]int64{flexKey: 10},
			wantBlocks:  unevenWant,
		},
		{
			name:        "max confirmations win when they are the larger",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 10},
			blockTimeMs: refMs,
			mimirs:      map[string]int64{maxConfKey: 500},
			wantBlocks:  500,
		},
		{
			name:        "a window shorter than one chain block is one block",
			chainBlock:  time.Duration(refMs*100) * time.Millisecond,
			constants:   map[string]int64{flexKey: 10},
			blockTimeMs: refMs,
			wantBlocks:  1,
		},
		{
			// THORNode takes a mimir of 0 as a window of no blocks (only a negative
			// one, unset, falls back to the default), so nothing replayed further
			// back could get its slash points back
			name:        "a mimir of zero is no window: one block",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 10},
			blockTimeMs: refMs,
			mimirs:      map[string]int64{flexKey: 0},
			wantBlocks:  1,
		},
		{
			name:        "a mimir of zero leaves max confirmations",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 10},
			blockTimeMs: refMs,
			mimirs:      map[string]int64{flexKey: 0, maxConfKey: 500},
			wantBlocks:  500,
		},
		{
			// a failed read returns 0 with the error: that is not a mimir of 0
			name:        "a mimir that cannot be read leaves the default",
			chainBlock:  fastChain,
			constants:   map[string]int64{flexKey: 10},
			blockTimeMs: refMs,
			mimirErr:    errors.New("thornode unreachable"),
			wantBlocks:  50,
		},
		{
			name:        "no window set is one block",
			chainBlock:  fastChain,
			constants:   map[string]int64{},
			blockTimeMs: refMs,
			wantBlocks:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner := &BlockScanner{
				cfg: config.BifrostBlockScannerConfiguration{
					ChainID:              common.BASEChain,
					ApproximateBlockTime: tc.chainBlock,
				},
				thorchainBridge: flexWindowBridge{
					lastObserved: lastObserved,
					constants:    tc.constants,
					blockTimeMs:  tc.blockTimeMs,
					mimirs:       tc.mimirs,
					mimirErr:     tc.mimirErr,
				},
				rollbackChan: make(chan int64, 1),
				stopChan:     make(chan struct{}),
			}
			if err := scanner.RollbackToLastObserved(); err != nil {
				t.Fatalf("rollback: %v", err)
			}
			if got := lastObserved - <-scanner.rollbackChan; got != tc.wantBlocks {
				t.Fatalf("rolled back %d blocks, want %d", got, tc.wantBlocks)
			}
		})
	}
}

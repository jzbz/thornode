package reporter

import (
	"time"

	"github.com/rs/zerolog/log"

	"gitlab.com/thorchain/thornode/v3/bifrost/blocktime"
)

// runner periodically triggers one report pass for every configured chain.
// A single THORChain-paced ticker is sufficient because solvency reporting no
// longer depends on observing an exact external-chain block boundary. The
// timer is re-armed with blocktime.Get() after each tick, so it follows
// BLOCKTIMEMS. It is a local timer rather than a blocktime.Ticker so that every
// read of the block time happens on this goroutine, which the dispatcher's
// WaitGroup covers; a Ticker's goroutine can still read it after Stop returns.
func (d *dispatcher) runner() {
	logger := log.Logger.With().Str("module", "reporter_runner").Logger()
	logger.Info().Msg("runner started")
	defer func() {
		logger.Info().Msg("runner stopped")
	}()

	timer := time.NewTimer(blocktime.Get())
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			d.processRunnerTick()
			timer.Reset(blocktime.Get())
		case <-d.stopper:
			return
		}
	}
}

func (d *dispatcher) processRunnerTick() {
	for _, client := range d.chains {
		chain := client.GetChain()
		if d.chainActiveCheck != nil && !d.chainActiveCheck(chain) {
			d.logger.Debug().Stringer("chain", chain).Msg("skip runner check for inactive chain client")
			continue
		}
		d.logger.Debug().Stringer("chain", chain).Msg("runner triggered check for chain")
		d.enqueueProcess(chain, fromRunner, 0, nil)
	}
}

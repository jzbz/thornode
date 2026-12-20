package reporter

import (
	"context"
	"fmt"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"gitlab.com/thorchain/thornode/v3/bifrost/blocktime"
	"gitlab.com/thorchain/thornode/v3/common"
)

// createReporters creates the reporter set for a chain client.
// At the moment only solvency reporting is supported.
func createReporters(client ChainClient, thorchainBridge ThorchainBridge) Reporters {
	// all chains report solvency
	reporters := Reporters{newSolvencyReporter(client, thorchainBridge)}

	// add other reporters here when implemented

	return reporters
}

type reportTask struct {
	from   triggeredFrom
	height int64
	// done, when set, is closed once the task has been processed or dropped.
	done chan struct{}
}

func (t reportTask) finish() {
	if t.done != nil {
		close(t.done)
	}
}

const (
	chainTaskQueueSize = 64

	// TRON uses height-19 for solvency reports.
	tronSolvencyFinalityBlocks = 19
)

type dispatcher struct {
	ctx              context.Context
	logger           zerolog.Logger
	stopper          chan struct{}
	wg               *sync.WaitGroup
	chains           map[common.Chain]ChainClient
	thorchainBridge  ThorchainBridge
	solvencyAttester SolvencyAttester
	errCounter       *prometheus.CounterVec
	reporters        map[common.Chain]Reporters
	chainTaskQueues  map[common.Chain]chan reportTask
	chainActiveCheck func(common.Chain) bool
}

// NewDispatcher creates and starts a reporter dispatcher for all configured chains.
// It initializes per-chain reporters and async workers.
func NewDispatcher(chains map[common.Chain]ChainClient, chainActiveCheck func(common.Chain) bool, thorchainBridge ThorchainBridge, solvencyAttester SolvencyAttester, errCounter *prometheus.CounterVec, stopper chan struct{}, wg *sync.WaitGroup) Dispatcher {
	logger := log.Logger.With().Str("module", "reporter_dispatcher").Logger()
	ctx, cancel := context.WithCancel(context.Background())
	reporters := make(map[common.Chain]Reporters, len(chains))
	chainTaskQueues := make(map[common.Chain]chan reportTask, len(chains))
	for _, client := range chains {
		chain := client.GetChain()
		reporters[chain] = createReporters(client, thorchainBridge)
		chainTaskQueues[chain] = make(chan reportTask, chainTaskQueueSize)
	}

	d := &dispatcher{
		ctx:              ctx,
		logger:           logger,
		stopper:          stopper,
		wg:               wg,
		chains:           chains,
		thorchainBridge:  thorchainBridge,
		solvencyAttester: solvencyAttester,
		errCounter:       errCounter,
		reporters:        reporters,
		chainTaskQueues:  chainTaskQueues,
		chainActiveCheck: chainActiveCheck,
	}

	d.wg.Go(func() {
		<-d.stopper
		cancel()
	})

	d.start()

	return d
}

// start launches dispatcher background workers:
// - periodic chain runner
// - per-chain workers that serialize and attest each chain's reports
func (d *dispatcher) start() {
	for chain, taskQueue := range d.chainTaskQueues {
		d.wg.Go(func() {
			d.processChainQueue(chain, taskQueue)
		})
	}
	// A runner is only needed when at least one chain can receive periodic work.
	if len(d.chains) > 0 {
		d.wg.Go(d.runner)
	}
}

// Process runs a block-scanner-triggered processing pass for one chain and
// returns once every report it collected has been attested or has failed.
// The scanner therefore starts its next block only after its reports have gone
// into gossip. That does not order consensus: THORChain discards a report that
// lands below the chain's last observed height.
func (d *dispatcher) Process(chain common.Chain, height int64) {
	done := make(chan struct{})
	if !d.enqueueProcess(chain, fromBlockScanner, height, done) {
		return
	}
	select {
	case <-done:
	case <-d.stopper:
	}
}

func (d *dispatcher) processChainQueue(chain common.Chain, taskQueue <-chan reportTask) {
	logger := d.logger.With().Stringer("chain", chain).Logger()
	logger.Debug().Msg("chain reporter worker started")
	defer logger.Debug().Msg("chain reporter worker stopped")

	for {
		select {
		case <-d.stopper:
			return
		case task := <-taskQueue:
			d.processInternal(chain, task.from, task.height)
			task.finish()
		}
	}
}

// enqueueProcess reports whether the task was queued; done is closed once a
// queued task has been processed or dropped.
func (d *dispatcher) enqueueProcess(chain common.Chain, from triggeredFrom, height int64, done chan struct{}) bool {
	taskQueue, ok := d.chainTaskQueues[chain]
	if !ok {
		d.logger.Error().
			Stringer("chain", chain).
			Stringer("from", from).
			Int64("height", height).
			Msg("internal error: chain task queue not found")
		return false
	}

	task := reportTask{from: from, height: height, done: done}
	select {
	case taskQueue <- task:
		return true
	case <-d.stopper:
		return false
	default:
	}

	// Backpressure policy:
	// - runner ticks are periodic and can be dropped when busy;
	// - block-scanner triggers should prefer the latest height, so on overflow
	//   we best-effort remove one queued task and enqueue the latest.
	//
	// This is intentionally lossy: the queue can change between the failed send
	// above and the drain below, so the dropped task is not guaranteed to be the
	// one that made the queue look full or to be truly stale.
	if from == fromRunner {
		d.logger.Debug().
			Stringer("chain", chain).
			Int("queue_len", len(taskQueue)).
			Msg("dropping runner task: chain task queue is full")
		return false
	}

	select {
	case dropped := <-taskQueue:
		dropped.finish()
	default:
	}
	select {
	case taskQueue <- task:
		d.logger.Warn().
			Stringer("chain", chain).
			Stringer("from", from).
			Int64("height", height).
			Msg("chain task queue full: best-effort dropped one queued task and enqueued latest")
		return true
	case <-d.stopper:
	default:
		d.logger.Warn().
			Stringer("chain", chain).
			Stringer("from", from).
			Int64("height", height).
			Msg("chain task queue full: dropping task")
	}
	return false
}

// processInternal processes one reporting task.
// This method is invoked by a dedicated per-chain worker, so ShouldReport and Collect
// are serialized per chain by design.
func (d *dispatcher) processInternal(chain common.Chain, from triggeredFrom, height int64) {
	logger := d.logger.With().Stringer("chain", chain).Stringer("from", from).Int64("height", height).Logger()

	var allMsgs ReportBatch
	reporters, ok := d.reporters[chain]
	if !ok {
		logger.Error().Msg("internal error: reporters not found for chain")
		return
	}
	if height <= 0 {
		eligibleReporters := make(Reporters, 0, len(reporters))
		for _, rep := range reporters {
			if rep.ShouldResolveHeight(from) {
				eligibleReporters = append(eligibleReporters, rep)
			}
		}
		if len(eligibleReporters) == 0 {
			return
		}
		reporters = eligibleReporters
	}

	taskHeight, err := d.resolveTaskHeight(chain, from, height)
	if err != nil {
		logger.Err(err).Msg("failed to resolve report height")
		return
	}
	for _, rep := range reporters {
		// Re-evaluate the full predicate after resolving the height so a halt
		// cleared while this task was queued or resolving is respected.
		if !rep.ShouldReport(from, taskHeight) {
			continue
		}
		// collect all report messages from this reporter
		reportedMsgs, collectErr := rep.Collect(from, taskHeight)
		if collectErr != nil {
			logger.Err(collectErr).Stringer("reporter", rep).Msg("fail to collect reports")
			continue
		}
		allMsgs = append(allMsgs, reportedMsgs...)
	}
	if len(allMsgs) == 0 {
		return
	}
	// Attest on this chain's worker so the scanner is released only after
	// every report in the batch has gone into gossip, and a slow chain delays
	// only its own scanning. This includes a runner's halt-recovery batch, so
	// this chain's next scanner task queues behind it. sendMsg gives each
	// report one block time under d.ctx, but that does not cancel an ordinary
	// gossip lock wait.
	d.sendCollectedToThorchain(allMsgs)
}

func (d *dispatcher) resolveTaskHeight(chain common.Chain, from triggeredFrom, height int64) (int64, error) {
	if height > 0 {
		return height, nil
	}

	client, ok := d.chains[chain]
	if !ok {
		return 0, fmt.Errorf("chain client not found")
	}

	switch from {
	case fromRunner:
		h, err := client.GetHeight()
		if err != nil {
			return 0, fmt.Errorf("failed to get chain height: %w", err)
		}
		return h, nil
	case fromBlockScanner:
		h, err := client.GetBlockScannerHeight()
		if err != nil {
			return 0, fmt.Errorf("failed to get block scanner height: %w", err)
		}
		return h, nil
	default:
		return 0, fmt.Errorf("unknown trigger source: %s", from)
	}
}

// sendCollectedToThorchain routes each collected reporter message through the
// observer attestation path, which owns active-validator eligibility checks.
func (d *dispatcher) sendCollectedToThorchain(allMsgs ReportBatch) {
	for _, msg := range allMsgs {
		if err := d.sendMsg(msg); err != nil {
			if d.errCounter != nil {
				d.errCounter.WithLabelValues("fail_to_broadcast_solvency", "").Inc()
			}
			d.logger.Error().Err(err).Stringer("chain", msg.Chain).Int64("height", msg.Height).Msg("fail to attest solvency")
			continue
		}
		d.logger.Info().Stringer("chain", msg.Chain).Int64("height", msg.Height).Msg("solvency report sent to thorchain")
	}
}

// sendMsg routes reporter messages through the observer attestation path.
// Solvency is the only supported reporter today, so preserve the previous
// supermajority-gated observer behavior instead of directly broadcasting
// MsgSolvency transactions to THORChain.
func (d *dispatcher) sendMsg(msg common.Solvency) error {
	if d.solvencyAttester == nil {
		return fmt.Errorf("missing solvency attester for %s solvency report", msg.Chain)
	}

	ctx, cancel := context.WithTimeout(d.ctx, blocktime.Get())
	defer cancel()

	return d.solvencyAttester.AttestSolvency(ctx, msg)
}

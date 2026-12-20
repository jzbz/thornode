package watchers

import (
	"fmt"
	"strings"
	"time"

	"gitlab.com/thorchain/thornode/v3/common"
	acommon "gitlab.com/thorchain/thornode/v3/test/simulation/actors/common"
	. "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
	"gitlab.com/thorchain/thornode/v3/tools/thorscan"
)

// tssKeysignFailureEvent is x/thorchain/types.TSSKeysignFailure. THORNode emits it
// once the vault members agreed on a keysign failure, with the blamed node
// pubkeys in the "blame" attribute.
const tssKeysignFailureEvent = "tss_keysign_failure"

// NewKeysignFailures fails the run on the first agreed keysign failure. The
// divergence stage runs it: a validator whose local view differs (token list,
// daemon relay policy) must still build the same transaction as its peers, so
// no vault may fail to sign and no node may be blamed for it.
func NewKeysignFailures() *Watcher {
	thorscan.SetAPIEndpoint(thornodeURL)
	scanner := thorscan.Scan(1, 0)

	return &Watcher{
		Name:     "KeysignFailures",
		Interval: time.Second,
		Fn: func(config *OpConfig) error {
			names := validatorNamesByPubKey(config)
			for {
				select {
				case block := <-scanner:
					if failures := keysignFailuresInBlock(block, names); len(failures) > 0 {
						return fmt.Errorf("keysign failure at height %d: %s", block.Header.Height, strings.Join(failures, "; "))
					}
				case <-time.After(10 * time.Millisecond):
					return nil
				}
			}
		},
	}
}

// validatorNamesByPubKey maps each simulation validator's node pubkey to its
// mocknet name, so a blame reads "cat" rather than a bech32 pubkey.
func validatorNamesByPubKey(config *OpConfig) map[string]string {
	names := make(map[string]string)
	if config == nil {
		return names
	}
	for i, user := range config.NodeUsers {
		if user == nil || i >= len(acommon.MocknetValidatorNames) {
			continue
		}
		names[user.PubKey(common.THORChain).String()] = acommon.MocknetValidatorNames[i]
	}
	return names
}

// keysignFailuresInBlock describes every agreed keysign failure in the block.
func keysignFailuresInBlock(block *thorscan.BlockResponse, names map[string]string) []string {
	if block == nil {
		return nil
	}
	events := append([]map[string]string{}, block.BeginBlockEvents...)
	events = append(events, block.FinalizeBlockEvents...)
	events = append(events, block.EndBlockEvents...)
	for _, tx := range block.Txs {
		if tx.Result.Events != nil {
			events = append(events, tx.Result.Events...)
		}
	}

	var failures []string
	for _, event := range events {
		if event["type"] != tssKeysignFailureEvent {
			continue
		}
		var blamed []string
		for _, pubKey := range strings.Split(event["blame"], ",") {
			pubKey = strings.TrimSpace(pubKey)
			if pubKey == "" {
				continue
			}
			if name, ok := names[pubKey]; ok {
				pubKey = name
			}
			blamed = append(blamed, pubKey)
		}
		failures = append(failures, fmt.Sprintf("vault=%s round=%q reason=%q blame=[%s]",
			event["pubkey"], event["round"], event["reason"], strings.Join(blamed, ",")))
	}
	return failures
}

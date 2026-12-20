package watchers

import (
	"strings"
	"testing"

	"gitlab.com/thorchain/thornode/v3/tools/thorscan"
)

func TestKeysignFailuresInBlock(t *testing.T) {
	if got := keysignFailuresInBlock(nil, nil); got != nil {
		t.Fatalf("nil block: got %v", got)
	}

	block := &thorscan.BlockResponse{}
	block.Header.Height = 7
	block.EndBlockEvents = []map[string]string{{"type": "security"}, {"type": "outbound"}}
	if got := keysignFailuresInBlock(block, nil); len(got) != 0 {
		t.Fatalf("no keysign failure expected, got %v", got)
	}

	tx := thorscan.BlockTx{}
	tx.Result.Events = []map[string]string{{
		"type":   tssKeysignFailureEvent,
		"pubkey": "tthorpub1vault",
		"round":  "SignRound1Message",
		"reason": "fail to sign",
		"blame":  "tthorpub1cat, tthorpub1unknown",
	}}
	block.Txs = []thorscan.BlockTx{tx}
	block.FinalizeBlockEvents = []map[string]string{{"type": tssKeysignFailureEvent, "pubkey": "tthorpub1other", "blame": ""}}

	got := keysignFailuresInBlock(block, map[string]string{"tthorpub1cat": "cat"})
	if len(got) != 2 {
		t.Fatalf("expected two failures, got %v", got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		`vault=tthorpub1vault round="SignRound1Message" reason="fail to sign" blame=[cat,tthorpub1unknown]`,
		`vault=tthorpub1other round="" reason="" blame=[]`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %q", want, joined)
		}
	}
}

func TestValidatorNamesByPubKeyToleratesNil(t *testing.T) {
	if got := validatorNamesByPubKey(nil); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

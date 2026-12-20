package tss

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/keysign"
	tcommon "gitlab.com/thorchain/thornode/v3/common"
)

// lockedBuffer is a log sink the four servers' keysign goroutines share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// windows returns the closed join windows logged for msgID.
func (b *lockedBuffer) windows(msgID string) []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(b.buf.Bytes()))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if !strings.Contains(sc.Text(), "keysign join window closed") {
			continue
		}
		var line map[string]any
		if json.Unmarshal(sc.Bytes(), &line) == nil && line["msg_id"] == msgID {
			out = append(out, line)
		}
	}
	return out
}

// doTestKeysignJoinTelemetry runs a real four-node keysign on the leader
// rotation path and checks that exactly one node, the leader of the attempt
// whose party formed, logs a closed join window that accounts for all four
// members as in the party, not picked or late, with nobody absent. The member
// that asks just after the party reached the threshold is late, by a few ms.
func (s *FourNodeTestSuite) doTestKeysignJoinTelemetry(c *C, poolPubKey string, algo tcommon.SigningAlgo) {
	sink := &lockedBuffer{}
	saved := make([]zerolog.Logger, partyNum)
	for i, server := range s.servers {
		saved[i] = server.logger
		server.logger = zerolog.New(sink)
	}
	defer func() {
		for i, server := range s.servers {
			server.logger = saved[i]
		}
	}()

	// a fresh slice per request: KeySign sorts the request's messages in place
	messages := func() []string {
		return []string{
			base64.StdEncoding.EncodeToString(hash([]byte("join-telemetry-1"))),
			base64.StdEncoding.EncodeToString(hash([]byte("join-telemetry-2"))),
		}
	}
	// only this keysign's windows count, whatever else closes meanwhile
	msgID, err := s.servers[0].requestToMsgId(keysign.NewRequest(poolPubKey, algo, messages(), 10, copyTestPubKeys(), keysignLeaderRotationVersion))
	c.Assert(err, IsNil)
	var wg sync.WaitGroup
	for i := 0; i < partyNum; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := keysign.NewRequest(poolPubKey, algo, messages(), 10, copyTestPubKeys(), keysignLeaderRotationVersion)
			res, err := s.servers[idx].KeySign(req)
			c.Check(err, IsNil)
			c.Check(res.Signatures, HasLen, 2)
		}(i)
	}
	wg.Wait()

	// the window closes a party timeout after the party formed
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && len(sink.windows(msgID)) == 0 {
		time.Sleep(250 * time.Millisecond)
	}
	time.Sleep(time.Second) // a second report, which there must not be
	windows := sink.windows(msgID)
	c.Assert(windows, HasLen, 1)
	w := windows[0]
	notPicked, _ := w["not_picked"].([]any)
	late, _ := w["late"].([]any)
	party, _ := w["party"].(float64)
	c.Check(int(party)+len(notPicked)+len(late), Equals, partyNum, Commentf("%v", w))
	for _, key := range []string{"absent_online", "absent_offline", "unconfirmed"} {
		list, _ := w[key].([]any)
		c.Check(list, HasLen, 0, Commentf("%s: %v", key, w))
	}
	c.Check(w["early_dropped"], Equals, false, Commentf("%v", w))
}

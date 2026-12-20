package watchers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	stypes "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

func TestSolvencyWatcherIgnoresZeroValueHalts(t *testing.T) {
	server, restore := setupSolvencyWatcherTestServer(t, func(count int) string {
		return `{"SOLVENCYHALTBCHCHAIN":0}`
	})
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	if err := watcher.Fn(nil); err != nil {
		t.Fatalf("expected zero-valued halt to be ignored, got %v", err)
	}
}

func TestSolvencyWatcherLogOnlyReturnsBeforeRetries(t *testing.T) {
	var mimirRequests atomic.Int32
	var otherRequests atomic.Int32
	server, restore := setupSolvencyWatcherHTTPServer(
		t,
		func(path string, _ int) string {
			if path == "/thorchain/mimir" {
				mimirRequests.Add(1)
				return `{"SOLVENCYHALTXMRCHAIN":1735}`
			}
			otherRequests.Add(1)
			return `[]`
		},
	)
	defer server.Close()
	defer restore()

	config := &stypes.OpConfig{}
	config.SetSolvencyHaltLogOnly(true)
	watcher := NewSolvencyHalt()
	if err := watcher.Fn(config); err != nil {
		t.Fatalf("expected log-only solvency halt to be ignored, got %v", err)
	}
	if got := mimirRequests.Load(); got != 1 {
		t.Fatalf("expected one mimir request without retries, got %d", got)
	}
	if got := otherRequests.Load(); got != 0 {
		t.Fatalf("expected log-only mode to skip ancillary requests, got %d", got)
	}
}

func TestSolvencyWatcherIgnoresTransientHalts(t *testing.T) {
	server, restore := setupSolvencyWatcherTestServer(t, func(count int) string {
		if count == 1 {
			return `{"SOLVENCYHALTBCHCHAIN":2762}`
		}
		return `{"SOLVENCYHALTBCHCHAIN":0}`
	})
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	if err := watcher.Fn(nil); err != nil {
		t.Fatalf("expected transient solvency halt to clear, got %v", err)
	}
}

func TestSolvencyWatcherFailsPersistentHalts(t *testing.T) {
	server, restore := setupSolvencyWatcherTestServer(t, func(count int) string {
		return `{"SOLVENCYHALTBCHCHAIN":2762}`
	})
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	err := watcher.Fn(nil)
	if err == nil {
		t.Fatal("expected persistent solvency halt to abort watcher")
	}
	if !strings.Contains(err.Error(), "SOLVENCYHALTBCHCHAIN=2762") {
		t.Fatalf("expected BCH solvency halt error, got %v", err)
	}
}

func TestSolvencyWatcherIgnoresPendingRagnarokHaltsThatAutoClear(t *testing.T) {
	server, restore := setupSolvencyWatcherHTTPServer(
		t,
		func(path string, count int) string {
			switch path {
			case "/thorchain/mimir":
				if count <= 3 {
					return `{"SOLVENCYHALTBTCCHAIN":2777}`
				}
				return `{"SOLVENCYHALTBTCCHAIN":0}`
			case "/thorchain/queue/outbound":
				return `[{"chain":"BTC","memo":"RAGNAROK:2730"}]`
			default:
				return `{}`
			}
		},
	)
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	if err := watcher.Fn(nil); err != nil {
		t.Fatalf("expected pending ragnarok solvency halt to clear, got %v", err)
	}
}

func TestSolvencyWatcherIgnoresPersistentPendingRagnarokHalts(t *testing.T) {
	server, restore := setupSolvencyWatcherHTTPServer(
		t,
		func(path string, count int) string {
			switch path {
			case "/thorchain/mimir":
				return `{"SOLVENCYHALTBTCCHAIN":2777}`
			case "/thorchain/queue/outbound":
				return `[{"chain":"BTC","memo":"RAGNAROK:2730"}]`
			default:
				return `{}`
			}
		},
	)
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	if err := watcher.Fn(nil); err != nil {
		t.Fatalf("expected persistent pending-ragnarok solvency halt to be ignored, got %v", err)
	}
}

func TestSolvencyWatcherIgnoresPersistentActiveRagnarokHalts(t *testing.T) {
	server, restore := setupSolvencyWatcherHTTPServer(
		t,
		func(path string, count int) string {
			switch path {
			case "/thorchain/mimir":
				return `{"SOLVENCYHALTXMRCHAIN":1735,"RAGNAROK-XMR-XMR":1}`
			case "/thorchain/queue/outbound":
				return `[]`
			default:
				return `{}`
			}
		},
	)
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	if err := watcher.Fn(nil); err != nil {
		t.Fatalf("expected persistent active-ragnarok solvency halt to be ignored, got %v", err)
	}
}

func TestSolvencyWatcherFailsPersistentHaltsWithoutMatchingRagnarok(t *testing.T) {
	server, restore := setupSolvencyWatcherHTTPServer(
		t,
		func(path string, count int) string {
			switch path {
			case "/thorchain/mimir":
				return `{"SOLVENCYHALTXMRCHAIN":1735,"RAGNAROK-BTC-BTC":1}`
			case "/thorchain/queue/outbound":
				return `[]`
			default:
				return `{}`
			}
		},
	)
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	err := watcher.Fn(nil)
	if err == nil {
		t.Fatal("expected persistent XMR solvency halt without matching ragnarok to fail")
	}
	if !strings.Contains(err.Error(), "SOLVENCYHALTXMRCHAIN=1735") {
		t.Fatalf("expected XMR solvency halt error, got %v", err)
	}
}

func TestSolvencyWatcherIgnoresExtendedTransientXMRHalt(t *testing.T) {
	server, restore := setupSolvencyWatcherHTTPServer(
		t,
		func(path string, count int) string {
			switch path {
			case "/thorchain/mimir":
				if count <= 2 {
					return `{"SOLVENCYHALTXMRCHAIN":1735}`
				}
				return `{"SOLVENCYHALTXMRCHAIN":0}`
			case "/thorchain/queue/outbound":
				return `[]`
			default:
				return `{}`
			}
		},
	)
	defer server.Close()
	defer restore()

	watcher := NewSolvencyHalt()
	if err := watcher.Fn(nil); err != nil {
		t.Fatalf("expected extended transient XMR solvency halt to clear, got %v", err)
	}
}

func TestSolvencyWatcherRechecksNonXMRHaltDuringXMRWait(t *testing.T) {
	for _, tc := range []struct {
		name            string
		recheckedMimir  string
		networkRagnarok bool
		outboundQueue   string
		wantError       string
	}{
		{
			name:           "transient BTC halt clears",
			recheckedMimir: `{}`,
		},
		{
			name:            "network Ragnarok starts",
			recheckedMimir:  `{"SOLVENCYHALTBTCCHAIN":2777}`,
			networkRagnarok: true,
		},
		{
			name:           "BTC has pending Ragnarok outbounds",
			recheckedMimir: `{"SOLVENCYHALTBTCCHAIN":2777}`,
			outboundQueue:  `[{"chain":"BTC","memo":"RAGNAROK:2730"}]`,
		},
		{
			name:           "BTC has active Ragnarok Mimir",
			recheckedMimir: `{"SOLVENCYHALTBTCCHAIN":2777,"RAGNAROK-BTC-BTC":1}`,
		},
		{
			name:           "persistent BTC halt with unrelated Ragnarok",
			recheckedMimir: `{"SOLVENCYHALTBTCCHAIN":2778,"RAGNAROK-ETH-ETH":1}`,
			wantError:      "solvency halt detected: SOLVENCYHALTBTCCHAIN=2778",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, restore := setupSolvencyWatcherHTTPServer(t, func(path string, count int) string {
				switch path {
				case "/thorchain/mimir":
					switch count {
					case 1, 2, 3: // Initial read, ordinary recheck, and Ragnarok Mimir lookup.
						return `{"SOLVENCYHALTXMRCHAIN":1735}`
					case 4: // XMR clears and BTC halts during the extended wait.
						return `{"SOLVENCYHALTBTCCHAIN":2777}`
					default:
						return tc.recheckedMimir
					}
				case "/thorchain/ragnarok":
					if count > 1 && tc.networkRagnarok {
						return `true`
					}
					return `false`
				default:
					if count > 1 && tc.outboundQueue != "" {
						return tc.outboundQueue
					}
					return `[]`
				}
			})
			defer server.Close()
			defer restore()

			var gotError string
			if err := NewSolvencyHalt().Fn(nil); err != nil {
				gotError = err.Error()
			}
			if gotError != tc.wantError {
				t.Fatalf("watcher returned error %q, want %q", gotError, tc.wantError)
			}
		})
	}
}

func TestSolvencyWatcherResumesXMRWaitAfterOtherHaltClears(t *testing.T) {
	server, restore := setupSolvencyWatcherHTTPServer(t, func(path string, count int) string {
		switch path {
		case "/thorchain/mimir":
			switch count {
			case 1, 2, 3, 5:
				return `{"SOLVENCYHALTXMRCHAIN":1735}`
			case 4:
				return `{"SOLVENCYHALTXMRCHAIN":1735,"SOLVENCYHALTBTCCHAIN":2777}`
			default:
				return `{}`
			}
		case "/thorchain/ragnarok":
			return `false`
		default:
			return `[]`
		}
	})
	defer server.Close()
	defer restore()
	xmrSolvencyHaltRecheckAttempts = 2

	if err := NewSolvencyHalt().Fn(nil); err != nil {
		t.Fatalf("expected XMR to clear on the remaining retry, got %v", err)
	}
}

func setupSolvencyWatcherTestServer(t *testing.T, responder func(count int) string) (*httptest.Server, func()) {
	return setupSolvencyWatcherHTTPServer(t, func(path string, count int) string {
		if path == "/thorchain/mimir" {
			return responder(count)
		}
		return `[]`
	})
}

func setupSolvencyWatcherHTTPServer(t *testing.T, responder func(path string, count int) string) (*httptest.Server, func()) {
	t.Helper()

	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests[r.URL.Path]++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responder(r.URL.Path, requests[r.URL.Path])))
	}))

	originalURL := thornodeURL
	originalClient := httpClient
	originalAttempts := solvencyHaltRecheckAttempts
	originalDelay := solvencyHaltRecheckDelay
	originalXMRAttempts := xmrSolvencyHaltRecheckAttempts
	originalXMRDelay := xmrSolvencyHaltRecheckDelay

	thornodeURL = server.URL
	httpClient = server.Client()
	solvencyHaltRecheckAttempts = 1
	solvencyHaltRecheckDelay = 0
	xmrSolvencyHaltRecheckAttempts = 1
	xmrSolvencyHaltRecheckDelay = 0

	restore := func() {
		thornodeURL = originalURL
		httpClient = originalClient
		solvencyHaltRecheckAttempts = originalAttempts
		solvencyHaltRecheckDelay = originalDelay
		xmrSolvencyHaltRecheckAttempts = originalXMRAttempts
		xmrSolvencyHaltRecheckDelay = originalXMRDelay
	}

	return server, restore
}

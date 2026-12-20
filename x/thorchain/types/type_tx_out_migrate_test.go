package types

import "testing"

// IsMigrateMemoForHeight matches only the exact MIGRATE:<height> item a
// retiring vault's PendingTxBlockHeights entry refers to; the keeper and the
// solvency check both depend on it.
func TestIsMigrateMemoForHeight(t *testing.T) {
	for _, tc := range []struct {
		memo   string
		height int64
		want   bool
	}{
		{"MIGRATE:100", 100, true},
		{"migrate:100", 100, true},
		{"MiGrAtE:100", 100, true},
		{"MIGRATE:100|extra", 100, true},
		{"MIGRATE:100:extra", 100, true},
		{"MIGRATE:101", 100, false},
		{"MIGRATE:", 100, false},
		{"MIGRATE", 100, false},
		{"MIGRATE:abc", 100, false},
		{"MIGRATE:-100", 100, false},
		{"OUT:100", 100, false},
		{"CONSOLIDATE:100", 100, false},
		{"", 100, false},
	} {
		if got := IsMigrateMemoForHeight(tc.memo, tc.height); got != tc.want {
			t.Errorf("IsMigrateMemoForHeight(%q, %d) = %v, want %v", tc.memo, tc.height, got, tc.want)
		}
	}
}

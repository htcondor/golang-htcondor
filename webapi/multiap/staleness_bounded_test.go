package multiap

import (
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestStalenessBounded: the hub's StalenessSeconds is computed from the
// syncstatus heartbeat alone. Next to a jobs stream still replaying it is
// only how recent the heartbeat is, and must not be presented as how far
// behind the AP's jobs are.
func TestStalenessBounded(t *testing.T) {
	for _, tc := range []struct {
		name, row string
		want      bool
	}{
		{"fresh", `State = "fresh"; StalenessSeconds = 7; JobsConnected = true; JobsSynced = true; SyncStatusConnected = true; SyncStatusSynced = true`, true},
		{"stale by staleness", `State = "stale"; Reason = "staleness exceeds 60s"; StalenessSeconds = 412; JobsConnected = true; JobsSynced = true; SyncStatusConnected = true; SyncStatusSynced = true`, true},
		// ap2002.chtc.wisc.edu's row on the CHTC dev hub.
		{"jobs catching up", `State = "stale"; Reason = "the jobs stream is catching up"; StalenessSeconds = 9; JobsConnected = true; JobsSynced = false; SyncStatusConnected = true; SyncStatusSynced = true`, false},
		{"jobs not connected", `State = "stale"; StalenessSeconds = 9; JobsConnected = false; JobsSynced = false; SyncStatusConnected = true; SyncStatusSynced = true`, false},
		{"syncstatus replaying", `State = "stale"; StalenessSeconds = 9; JobsConnected = true; JobsSynced = true; SyncStatusConnected = true; SyncStatusSynced = false`, false},
		{"no lag", `State = "stale"; Reason = "no heartbeat with a measured lag received yet"; JobsConnected = true; JobsSynced = true; SyncStatusConnected = true; SyncStatusSynced = true`, false},
		{"hub without Synced flags", `State = "fresh"; StalenessSeconds = 7; JobsConnected = true; SyncStatusConnected = true`, true},
		{"hub without Synced flags, disconnected", `State = "stale"; StalenessSeconds = 7; JobsConnected = false; SyncStatusConnected = true`, false},
		{"no jobs stream", `State = "fresh"; StalenessSeconds = 7`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ad, err := classad.Parse(`[ScheddName = "ap"; ` + tc.row + `]`)
			if err != nil {
				t.Fatal(err)
			}
			src, ok := ParseSource(ad)
			if !ok {
				t.Fatal("row not parsed")
			}
			if got := src.StalenessBounded(); got != tc.want {
				t.Errorf("StalenessBounded = %v, want %v", got, tc.want)
			}
		})
	}
}

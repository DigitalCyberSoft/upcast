package session_test

// quality_test.go - issue #5: the keystone quality path end-to-end. Load a
// real media file through the keystone /load-media endpoint, switch quality
// via ?quality=480p, and verify /status reports the applied preset and the
// server-owned preset list (with selected/recommended markers). The factory
// unit test pins the ffmpeg args; this test pins the wiring: the quality
// param reaches the loader and the status surface reflects it.

import (
	"testing"
	"time"
)

// getJSON is shared with features_test.go.

// waitForStatus polls /status until pred holds (the /load-media calls are
// synchronous, so this is only needed for the initial load to land).
func waitForStatus(t *testing.T, port int, pred func(map[string]interface{}) bool) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st := getJSON(t, port, "/status?keystoneId=phone-1&keystoneVersion=2")
		if pred(st) {
			return st
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for /status condition: %v", getJSON(t, port, "/status?keystoneId=phone-1&keystoneVersion=2"))
	return nil
}

// qualityRowID extracts the id of the preset row at index i, or "".
func qualityRowID(t *testing.T, list interface{}, i int) string {
	t.Helper()
	rows, _ := list.([]interface{})
	if i < 0 || i >= len(rows) {
		return ""
	}
	row, _ := rows[i].(map[string]interface{})
	id, _ := row["id"].(string)
	return id
}

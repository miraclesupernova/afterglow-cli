package main

import (
	"os"
	"testing"
	"time"
)

// In a file of its own that imports nothing of the server: the published CLI
// (scripts/publish/packages.sh) takes only such tests, and needs this one.
func TestMain(m *testing.M) {
	partBackoff = time.Millisecond // the retries' waits, not their number, are what a test may skip
	checkPoll = time.Millisecond
	apiWait = time.Millisecond
	os.Exit(m.Run())
}

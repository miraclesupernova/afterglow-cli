package main

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// checkPoll is how often publish asks whether the installers' checks are
// done, and checkWait how long it waits in all: Afterglow reads each
// installer back from storage to check its SHA-256, a few minutes for the
// largest, and fails a check storage keeps refusing well inside the hour.
// A test shortens checkPoll.
var (
	checkPoll = 3 * time.Second
	checkWait = time.Hour
)

// pollFailures is how many reads of the release in a row may fail with a
// network error or a 5xx before the wait gives up: a blip during an hour's
// wait shouldn't throw away uploads that are being checked. Each retry
// waits twice as long as the last (3s, 6s, ... 48s: about a minute and a
// half in all).
const pollFailures = 5

// waitChecked waits until every installer of the release has passed its
// check. One that failed ends the wait with Afterglow's reason; running
// publish again uploads it anew.
func (p publisher) waitChecked(ctx context.Context, releaseID string) error {
	deadline := time.Now().Add(checkWait)
	said := false
	for {
		r, err := p.pollRelease(ctx, releaseID)
		if err != nil {
			return err
		}
		left, err := checking(r)
		if err != nil || left == 0 {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d installer(s) are still being checked after %s; run publish again later to publish %s", left, checkWait, r.Version)
		}
		if !said {
			p.say("Waiting for Afterglow to check %d installer(s)...", left)
			said = true
		}
		if err := pause(ctx, checkPoll); err != nil {
			return err
		}
	}
}

// pollRelease reads the release, trying again after a network error or a
// 5xx, up to pollFailures times in a row, each wait twice the last.
func (p publisher) pollRelease(ctx context.Context, releaseID string) (releaseJSON, error) {
	for failures := 0; ; failures++ {
		var r releaseJSON
		err := p.api.do(ctx, http.MethodGet, "/v1/releases/"+releaseID, nil, &r)
		if err == nil || !retryable(err) || failures >= pollFailures {
			return r, err
		}
		if err := pause(ctx, checkPoll<<failures); err != nil {
			return r, err
		}
	}
}

// pause waits d, or until ctx ends.
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// checking is how many of r's installers are still being checked, or the
// reason one failed its check.
func checking(r releaseJSON) (int, error) {
	n := 0
	for i := range r.Artifacts {
		a := &r.Artifacts[i]
		switch a.State {
		case "failed":
			return 0, fmt.Errorf("%s: Afterglow's check of the upload failed: %s; run publish again to upload it anew", a.FileName, a.Failure)
		case "verifying":
			n++
		}
	}
	return n, nil
}

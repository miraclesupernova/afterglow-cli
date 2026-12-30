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

// waitChecked waits until every installer of the release has passed its
// check, and leaves the release as it then is in r. One that failed ends the
// wait with Afterglow's reason; running publish again uploads it anew.
func (p publisher) waitChecked(ctx context.Context, r *releaseJSON) error {
	deadline := time.Now().Add(checkWait)
	said := false
	for {
		if err := p.call(ctx, r, http.MethodGet, nil); err != nil {
			return err
		}
		left, err := p.checking(*r)
		if err != nil || left == 0 {
			return err
		}
		if time.Now().After(deadline) {
			return temporaryErrorf("%d installer(s) are still being checked after %s; run publish again later to publish %s", left, checkWait, r.Version)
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

// checking is how many of r's installers are still being checked, or the
// reason one failed its check.
func (p publisher) checking(r releaseJSON) (int, error) {
	n, next := 0, "run publish again to upload it anew"
	if p.opts.existingDraft {
		next = "run the command that uploaded it again, then this one"
	}
	for i := range r.Artifacts {
		a := &r.Artifacts[i]
		switch a.State {
		case "failed":
			return 0, &exitError{exitFailed, "CHECK_FAILED", fmt.Errorf("%s: Afterglow's check of the upload failed: %s; %s", a.FileName, a.Failure, next)}
		case "verifying":
			n++
		}
	}
	return n, nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// publish uploads every installer to the version's release and publishes
// it. Running it again resumes: installers already uploaded with the same
// SHA-256 are kept, changed ones (and any whose check failed) are
// replaced, and pending ones are resumed. Afterglow checks each uploaded
// installer's SHA-256 before the release may be published, so publish
// waits for the checks.
func (p publisher) publish(ctx context.Context, files []installer) error {
	r, err := p.release(ctx)
	if err != nil {
		return err
	}
	switch r.State {
	case "published":
		if holdsAll(r, files) {
			p.say("%s is already published with these installers.", r.Version)
			return nil
		}
		return fmt.Errorf("%s is already published with other installers, and a published release can't change; publish a new version", r.Version)
	case "yanked":
		return fmt.Errorf("%s was yanked; publish a new version", r.Version)
	}
	if err := p.dropOthers(ctx, r, files); err != nil {
		return err
	}
	for _, in := range files {
		if err := p.installer(ctx, &r, in); err != nil {
			return fmt.Errorf("%s: %w", in.name, err)
		}
	}
	if p.opts.draft {
		p.say("%s is uploaded and left as a draft (%s); Afterglow checks each installer before it can be published.", r.Version, r.ID)
		return nil
	}
	if err := p.waitChecked(ctx, r.ID); err != nil {
		return err
	}
	if err := p.api.do(ctx, http.MethodPost, "/v1/releases/"+r.ID+"/publish", nil, &r); err != nil {
		return err
	}
	p.say("%s is published (%s).", r.Version, r.ID)
	return nil
}

// dropOthers removes the draft's installers for platforms this run doesn't
// upload, so the release ends up with exactly the files given.
func (p publisher) dropOthers(ctx context.Context, r releaseJSON, files []installer) error {
	for i := range r.Artifacts {
		a := &r.Artifacts[i]
		kept := false
		for _, in := range files {
			kept = kept || (a.Platform == in.platform && a.Arch == in.arch)
		}
		if !kept {
			if err := p.api.do(ctx, http.MethodDelete, "/v1/releases/"+r.ID+"/artifacts/"+a.ID, nil, nil); err != nil {
				return err
			}
			p.say("%s: removed, as it isn't among this run's installers.", a.FileName)
		}
	}
	return nil
}

// holdsAll reports whether r holds exactly these files, all fully uploaded.
func holdsAll(r releaseJSON, files []installer) bool {
	if len(r.Artifacts) != len(files) {
		return false
	}
	for _, in := range files {
		a := find(r, in)
		if a == nil || a.State != "uploaded" || !same(a, in) || a.FileName != in.name {
			return false
		}
	}
	return true
}

// same reports whether a has the same bytes and Sparkle signature as in.
// Any change to the signature means the installer is uploaded again.
func same(a *artifactJSON, in installer) bool {
	return a.SHA256 == in.sha256 && a.Size == in.size && a.Sparkle == in.sparkle
}

// reusable reports whether a, the draft's installer for in's target, is
// in's file and may be kept or resumed: not one whose check failed.
func reusable(a *artifactJSON, in installer) bool {
	return a != nil && same(a, in) && a.FileName == in.name && a.State != "failed"
}

// find is r's installer for in's platform and architecture, or nil.
func find(r releaseJSON, in installer) *artifactJSON {
	for i := range r.Artifacts {
		if r.Artifacts[i].Platform == in.platform && r.Artifacts[i].Arch == in.arch {
			return &r.Artifacts[i]
		}
	}
	return nil
}

// installer uploads in to the draft r unless it is already there.
func (p publisher) installer(ctx context.Context, r *releaseJSON, in installer) error {
	base := "/v1/releases/" + r.ID + "/artifacts"
	var ans uploadAnswer
	switch a := find(*r, in); {
	case reusable(a, in):
		if a.State == "uploaded" || a.State == "verifying" {
			p.say("%s: already uploaded.", in.name)
			return nil
		}
		if err := p.api.do(ctx, http.MethodPost, base+"/"+a.ID+"/upload", nil, &ans); err != nil {
			return err
		}
	default:
		if a != nil { // another build for this platform, or a failed check: replace it
			if err := p.api.do(ctx, http.MethodDelete, base+"/"+a.ID, nil, nil); err != nil {
				return err
			}
		}
		body := map[string]any{"platform": in.platform, "arch": in.arch, "file_name": in.name, "size": in.size, "sha256": in.sha256}
		if in.sparkle != "" {
			body["sparkle_signature"] = in.sparkle
		}
		if err := p.api.do(ctx, http.MethodPost, base, body, &ans); err != nil {
			return err
		}
	}
	return p.send(ctx, base+"/"+ans.Artifact.ID, in, ans.Upload)
}

// send uploads in's parts and completes the upload. Completing is
// idempotent, so it is retried unchanged after a network error or a 5xx. If
// storage or the server rejects the parts, or their URLs have expired, the
// upload starts over once with new URLs.
func (p publisher) send(ctx context.Context, artifactPath string, in installer, up uploadJSON) error {
	for attempt := 0; ; attempt++ {
		p.say("%s: uploading %s in %d part(s)...", in.name, size(in.size), len(up.Parts))
		parts, err := uploadParts(ctx, p.hc, in.path, in.size, up, p.opts.parallel, p.progress(in.name, len(up.Parts)))
		if err == nil {
			err = p.complete(ctx, artifactPath, up.UploadID, parts)
			if err == nil {
				p.say("%s: uploaded.", in.name)
				return nil
			}
		}
		startOver := code(err) == "UPLOAD_INCOMPLETE" || code(err) == "UPLOAD_MOVED" || errors.Is(err, errPartRefused)
		if attempt > 0 || !startOver {
			return err
		}
		var ans uploadAnswer
		if err := p.api.do(ctx, http.MethodPost, artifactPath+"/upload", nil, &ans); err != nil {
			return err
		}
		up = ans.Upload
	}
}

// complete asks the server to assemble the parts. It retries on network
// errors and 5xx responses, and treats ARTIFACT_UPLOADED (an earlier attempt
// succeeded) as success.
func (p publisher) complete(ctx context.Context, artifactPath, uploadID string, parts []partJSON) error {
	body := map[string]any{"upload_id": uploadID, "parts": parts}
	var err error
	for attempt := range partAttempts {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt*attempt) * partBackoff):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		err = p.api.do(ctx, http.MethodPost, artifactPath+"/complete", body, nil)
		if err == nil || code(err) == "ARTIFACT_UPLOADED" {
			return nil
		}
		if !retryable(err) {
			return err
		}
	}
	return err
}

// retryable reports whether err is a network error or a 5xx response.
func retryable(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return !ok || e.Status >= 500
}

// progress prints how far an upload has got, every tenth of its parts.
func (p publisher) progress(name string, parts int) func(done int) {
	step := max(1, parts/10)
	return func(done int) {
		if done%step == 0 || done == parts {
			p.say("%s: %d of %d parts", name, done, parts)
		}
	}
}

// size formats n bytes for display.
func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d bytes", n)
}

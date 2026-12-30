package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// publisher runs one release publish.
type publisher struct {
	api  *apiClient
	hc   *http.Client
	opts publishOptions
	say  func(format string, a ...any) // progress
}

// publish brings the version's release to what the command asks for, and
// returns it with the line that says so. Running it again resumes:
// installers already uploaded with the same SHA-256 are kept, changed ones
// (and any whose check failed) are replaced, and pending ones are sent
// again. Afterglow checks each uploaded installer's SHA-256 before the
// release may be published, so publish waits for the checks.
func (p publisher) publish(ctx context.Context, files []installer) (releaseJSON, string, error) {
	r, err := p.release(ctx)
	if err != nil {
		return r, "", err
	}
	switch r.State {
	case "published":
		r, err = p.published(ctx, r, files)
		return r, fmt.Sprintf("%s is already published%s with these installers (%s).", r.Version, p.inMode(), r.ID), err
	case "yanked":
		return r, "", conflictErrorf("%s was yanked; publish a new version", r.Version)
	}
	if p.opts.existingDraft {
		r, err = p.edit(ctx, r)
	} else {
		err = p.upload(ctx, &r, files)
	}
	if err != nil {
		return r, "", err
	}
	if p.opts.draft {
		if err = p.call(ctx, &r, http.MethodGet, nil); err == nil {
			err = p.changed(p.missing(r, files))
		}
		return r, fmt.Sprintf("%s is uploaded and left as a draft%s (%s); Afterglow checks each installer before it can be published.", r.Version, p.inMode(), r.ID), err
	}
	if err := p.waitChecked(ctx, &r); err != nil {
		return r, "", err
	}
	return p.finish(ctx, r, files)
}

// finish publishes the checked draft r. Another run may have changed it
// meanwhile, so it is compared with what this run was given: before it is
// published, before each new try, and as the API then has it.
func (p publisher) finish(ctx context.Context, r releaseJSON, files []installer) (releaseJSON, string, error) {
	if err := p.changed(p.differs(r, files)); err != nil {
		return r, "", err
	}
	p.say("Publishing %s: %s channel, %s.", r.Version, r.Channel, visibility(&r))
	published := errors.New("already published")
	var answer releaseJSON
	err := p.api.doWhile(ctx, http.MethodPost, "/v1/releases/"+r.ID+"/publish", nil, &answer, func() error {
		if err := p.call(ctx, &r, http.MethodGet, nil); err != nil {
			return err
		}
		if r.State != "draft" {
			return published
		}
		return p.changed(p.differs(r, files))
	})
	if err != nil && !errors.Is(err, published) && code(err) != "RELEASE_NOT_DRAFT" {
		return r, "", err
	}
	// Read back rather than taken from the answer, which another run, or a
	// try whose answer was lost, may have had instead.
	if err := p.call(ctx, &r, http.MethodGet, nil); err != nil {
		return r, "", err
	}
	if r.State != "published" {
		return r, "", conflictErrorf("%s is %s, not published: another run changed it", r.Version, r.State)
	}
	if d := p.differs(r, files); d != "" {
		return r, "", conflictErrorf("another run published %s, not as this one was given it: %s", r.Version, d)
	}
	if r.Waiting {
		p.say("Its public links start working once the account can take live payments (https://docs.afterglow.audio/docs/test-mode).")
	}
	return r, fmt.Sprintf("%s is published%s (%s).", r.Version, p.inMode(), r.ID), nil
}

// inMode is " in test mode" or " in live mode", or nothing when the key
// doesn't say.
func (p publisher) inMode() string {
	if m := p.api.mode(); m != "" {
		return " in " + m + " mode"
	}
	return ""
}

// find is the version's release, or nil.
func (p publisher) find(ctx context.Context) (*releaseJSON, error) {
	var list struct {
		Data []releaseJSON `json:"data"`
	}
	q := url.Values{"product_id": {p.opts.product}, "version": {p.opts.version}}
	if err := p.api.do(ctx, http.MethodGet, "/v1/releases?"+q.Encode(), nil, &list); err != nil {
		return nil, err
	}
	switch {
	case len(list.Data) == 0:
		return nil, nil // nil is "no such release"
	case len(list.Data) > 1 || list.Data[0].Version != p.opts.version:
		return nil, fmt.Errorf("the API answered with a release other than %s", p.opts.version)
	}
	return &list.Data[0], nil
}

// release returns the version's release, or creates a draft. Two jobs may
// both find none: the one that comes second takes the first one's.
func (p publisher) release(ctx context.Context) (releaseJSON, error) {
	found, err := p.find(ctx)
	if err != nil {
		return releaseJSON{}, err
	}
	if found != nil {
		return *found, nil
	}
	if p.opts.existingDraft {
		return releaseJSON{}, conflictErrorf("there is no draft of %s to publish%s; upload it with --draft first", p.opts.version, p.inMode())
	}
	body := p.opts.fields()
	body["product_id"], body["version"] = p.opts.product, p.opts.version
	var r releaseJSON
	err = p.api.do(ctx, http.MethodPost, "/v1/releases", body, &r)
	if err == nil && r.ID == "" {
		return r, errors.New("the API's answer names no release; check any proxy in between")
	}
	if code(err) == "RELEASE_VERSION_EXISTS" {
		if found, err = p.find(ctx); err == nil && found == nil {
			err = conflictErrorf("%s was made and deleted by another run; run publish again", p.opts.version)
		}
		if err == nil {
			r = *found
		}
	}
	return r, err
}

// edit sets the draft's channel, notes, date and public, as given.
func (p publisher) edit(ctx context.Context, r releaseJSON) (releaseJSON, error) {
	body := p.opts.fields()
	if len(body) == 0 {
		return r, nil
	}
	err := p.call(ctx, &r, http.MethodPatch, body)
	return r, err
}

// call sends method to r's path, and sets r to the release it
// answers with; an error leaves r as it was. The answer is read into a value
// of its own, since JSON's null leaves what a field held before.
func (p publisher) call(ctx context.Context, r *releaseJSON, method string, body any) error {
	var answer releaseJSON
	if err := p.api.do(ctx, method, "/v1/releases/"+r.ID, body, &answer); err != nil {
		return err
	}
	if answer.ID != r.ID {
		return errors.New("the API answered with another release, or none; check any proxy in between")
	}
	*r = answer
	return nil
}

// published answers a run for a version already published: fine when it is
// what this run would publish. Only public can still change, and only once
// everything else matches: a refused run changes nothing.
func (p publisher) published(ctx context.Context, r releaseJSON, files []installer) (releaseJSON, error) {
	d := p.difference(r, files)
	if d == "" {
		d = p.opts.changes(r)
	}
	if d != "" {
		return r, conflictErrorf("%s is already published, and a published release can't change: %s. Publish a new version", r.Version, d)
	}
	if p.opts.public == nil || *p.opts.public == r.Public {
		return r, nil
	}
	err := p.call(ctx, &r, http.MethodPatch, map[string]any{"public": *p.opts.public})
	return r, err
}

// pending is an installer the API has taken note of, waiting for its bytes.
type pending struct {
	in   installer
	path string // the installer's API path
	up   uploadJSON
}

// upload brings the draft r's installers to files. All are declared before
// any is sent, so one the API refuses (a name, the storage quota) costs no
// upload.
func (p publisher) upload(ctx context.Context, r *releaseJSON, files []installer) error {
	if err := p.drop(ctx, r, files); err != nil {
		return err
	}
	edited, err := p.edit(ctx, *r)
	if err != nil {
		return err
	}
	*r = edited
	var todo []pending
	for _, in := range files {
		u, err := p.declare(ctx, r, in)
		if err != nil {
			return fmt.Errorf("%s: %w", in.name, err)
		}
		if u != nil {
			todo = append(todo, *u)
		}
	}
	for i := range todo {
		if err := p.send(ctx, &todo[i]); err != nil {
			return fmt.Errorf("%s: %w", todo[i].in.name, err)
		}
	}
	return nil
}

// drop removes the draft's installers this run replaces and, unless
// --keep-others, those for platforms it doesn't upload, so the release ends
// up with exactly the files given.
func (p publisher) drop(ctx context.Context, r *releaseJSON, files []installer) error {
	var kept []artifactJSON
	for i := range r.Artifacts {
		a := &r.Artifacts[i]
		why := ""
		switch in := target(a, files); {
		case in == nil && !p.opts.keepOthers:
			why = "it isn't among this run's installers"
		case in != nil && !reusable(a, *in):
			why = "it is replaced"
		default:
			kept = append(kept, *a)
			continue
		}
		if err := p.api.do(ctx, http.MethodDelete, "/v1/releases/"+r.ID+"/artifacts/"+a.ID, nil, nil); err != nil && !notFound(err) {
			return err
		}
		p.say("%s: removed from the draft, as %s.", a.FileName, why)
	}
	r.Artifacts = kept
	return nil
}

// target is the file for a's platform and architecture, or nil.
func target(a *artifactJSON, files []installer) *installer {
	for i := range files {
		if a.Platform == files[i].platform && a.Arch == files[i].arch {
			return &files[i]
		}
	}
	return nil
}

// declare tells the API of in, or asks for its upload again when the draft
// already has it; nil when its bytes are there.
func (p publisher) declare(ctx context.Context, r *releaseJSON, in installer) (*pending, error) {
	u, err := p.declareOnce(ctx, r, in)
	if c := code(err); c != "ARTIFACT_EXISTS" && c != "ARTIFACT_UPLOADED" {
		return u, err
	}
	// The same command elsewhere, or a try whose answer was lost, got there.
	if readErr := p.call(ctx, r, http.MethodGet, nil); readErr != nil {
		return nil, readErr
	}
	if !reusable(find(*r, in), in) {
		return nil, p.changed("it has another installer for " + in.platform + "/" + in.arch)
	}
	return p.declareOnce(ctx, r, in)
}

func (p publisher) declareOnce(ctx context.Context, r *releaseJSON, in installer) (*pending, error) {
	path := "/v1/releases/" + r.ID + "/artifacts"
	var body any
	if a := find(*r, in); a == nil {
		body = in.fields()
	} else {
		if sentAlready(a) {
			p.say("%s: already uploaded.", in.name)
			return nil, nil // nil is "nothing to send"
		}
		path += "/" + a.ID + "/upload"
	}
	var ans uploadAnswer
	if err := p.api.do(ctx, http.MethodPost, path, body, &ans); err != nil {
		return nil, err
	}
	return &pending{in: in, path: "/v1/releases/" + r.ID + "/artifacts/" + ans.Artifact.ID, up: ans.Upload}, nil
}

// send uploads u's parts and completes the upload. If storage or the server
// rejects the parts, or their URLs have expired, the upload starts over once
// with new URLs.
func (p publisher) send(ctx context.Context, u *pending) error {
	for attempt := 0; ; attempt++ {
		p.say("%s: uploading %s in %d part(s)...", u.in.name, size(u.in.size), len(u.up.Parts))
		err := p.sendOnce(ctx, u)
		if err == nil {
			p.say("%s: uploaded.", u.in.name)
			return nil
		}
		startOver := code(err) == "UPLOAD_INCOMPLETE" || code(err) == "UPLOAD_MOVED" || errors.Is(err, errPartRefused)
		if !startOver {
			return err
		}
		if attempt > 0 {
			return temporaryErrorf("the upload was refused twice (%w). Its links last 12 hours: if it takes longer than that, use a faster connection or a higher --parallel", err)
		}
		p.say("%s: %s; starting its upload over.", u.in.name, oneLine(err.Error()))
		var ans uploadAnswer
		err = p.api.do(ctx, http.MethodPost, u.path+"/upload", nil, &ans)
		if code(err) == "ARTIFACT_UPLOADED" {
			return nil // the same command elsewhere finished it
		}
		if err != nil {
			return err
		}
		u.up = ans.Upload
	}
}

// sendOnce is one try of send. Completing is idempotent.
func (p publisher) sendOnce(ctx context.Context, u *pending) error {
	up := uploader{
		hc: p.hc, parallel: p.opts.parallel, stall: stallAfter, progress: p.progress(u.in.name, len(u.up.Parts)),
		retrying: func(part int, err error, wait time.Duration) {
			p.say("%s: part %d: %s; trying again in %s.", u.in.name, part, oneLine(err.Error()), wait)
		},
	}
	parts, err := up.send(ctx, u.in.path, u.in.size, u.up)
	if err != nil {
		return err
	}
	return p.api.do(ctx, http.MethodPost, u.path+"/complete", map[string]any{"upload_id": u.up.UploadID, "parts": parts}, nil)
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

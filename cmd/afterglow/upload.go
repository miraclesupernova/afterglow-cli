package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sync"
	"time"
)

// partJSON is one uploaded part, as the completion takes it.
type partJSON struct {
	Number int    `json:"number"`
	ETag   string `json:"etag"`
}

// partAttempts is how many times a part is tried before the upload fails,
// and partBackoff the first wait; each is twice the last, up to a minute:
// about four minutes in all. An installer whose upload stops is sent again
// from its first part, so an outage of a few minutes shouldn't cost hours.
const partAttempts = 10

var partBackoff = time.Second

// errPartRefused means storage rejected a part's signed URL, usually because
// it expired or the upload was aborted, so the upload starts over with new
// URLs.
var errPartRefused = errors.New("storage rejected the part's URL")

// checkPlan makes sure the server's part plan covers the file exactly, in
// order, and names only encrypted URLs, so a bad plan fails before anything
// is sent.
func checkPlan(size int64, up uploadJSON) error {
	if up.PartSize <= 0 || len(up.Parts) == 0 {
		return errors.New("the upload plan has no parts")
	}
	for i, p := range up.Parts {
		u, err := url.Parse(p.URL)
		if p.Number != i+1 || err != nil || u.Host == "" {
			return fmt.Errorf("the upload plan's part %d is malformed", i+1)
		}
		if u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
			return fmt.Errorf("the upload plan's part %d isn't an https URL", i+1)
		}
	}
	if n := int64(len(up.Parts)); n*up.PartSize < size || (n-1)*up.PartSize >= size {
		return fmt.Errorf("the upload plan's %d parts of %d bytes don't cover %d bytes", n, up.PartSize, size)
	}
	return nil
}

// uploader sends one installer's parts.
type uploader struct {
	hc       *http.Client
	parallel int
	stall    time.Duration
	progress func(done int)
	retrying func(part int, err error, wait time.Duration)
}

// send PUTs each part of path to its signed URL, at most parallel at once,
// and returns the parts with their ETags in order.
func (u uploader) send(ctx context.Context, path string, size int64, up uploadJSON) ([]partJSON, error) {
	if err := checkPlan(size, up); err != nil {
		return nil, err
	}
	f, err := os.Open(path) // G304: the file the user asked to upload
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	parts := make([]partJSON, len(up.Parts))
	jobs := make(chan int)
	var mu sync.Mutex
	var firstErr error
	done := 0
	var wg sync.WaitGroup
	for range min(max(1, u.parallel), len(up.Parts)) {
		wg.Go(func() {
			for i := range jobs {
				p := up.Parts[i]
				off := int64(p.Number-1) * up.PartSize
				etag, err := u.put(ctx, p, f, off, min(up.PartSize, size-off))
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = fmt.Errorf("part %d: %w", p.Number, err)
					cancel()
				}
				if err == nil {
					parts[i] = partJSON{Number: p.Number, ETag: etag}
					done++
					u.progress(done)
				}
				mu.Unlock()
			}
		})
	}
	for i := range up.Parts {
		select {
		case jobs <- i:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return parts, ctx.Err()
}

// put PUTs bytes off..off+n of f, retrying with growing waits, and returns
// its ETag.
func (u uploader) put(ctx context.Context, p partURLJSON, f io.ReaderAt, off, n int64) (string, error) {
	for attempt := 0; ; attempt++ {
		etag, err := u.putOnce(ctx, p.URL, f, off, n)
		if err == nil || !retryable(err) || attempt == partAttempts-1 || ctx.Err() != nil {
			return etag, err
		}
		if _, readErr := f.ReadAt(make([]byte, 1), off+n-1); readErr != nil {
			return "", errors.New("the file became shorter while it was uploading; run publish again")
		}
		wait := backoff(partBackoff, attempt, 60)
		u.retrying(p.Number, err, wait)
		if err := pause(ctx, wait); err != nil {
			return "", err
		}
	}
}

// errStalled is an upload whose bytes stopped moving: a connection that
// stays open and takes nothing has no other limit.
var errStalled = errors.New("the upload stopped moving")

// stallAfter is how long that may last.
const stallAfter = 2 * time.Minute

// watched is a part's body that puts off stop each time it is read, and
// calls it off at the end: from there the transport waits for the answer.
type watched struct {
	r     io.Reader
	stop  *time.Timer
	after time.Duration
}

func (w watched) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if err != nil {
		w.stop.Stop()
	} else {
		w.stop.Reset(w.after)
	}
	return n, err
}

// putOnce is one try of put. Each reads through its own SectionReader,
// because the transport may still be reading the previous try's body when
// the response arrives (ReadAt on a file is safe to share).
func (u uploader) putOnce(ctx context.Context, partURL string, f io.ReaderAt, off, n int64) (string, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := time.AfterFunc(u.stall, func() { cancel(errStalled) })
	defer stop.Stop()
	body := func() io.ReadCloser { return io.NopCloser(watched{io.NewSectionReader(f, off, n), stop, u.stall}) }
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, body())
	if err != nil {
		return "", errors.New("the part's URL is malformed") // not the URL: it holds a signature
	}
	req.ContentLength = n
	req.GetBody = func() (io.ReadCloser, error) { return body(), nil }
	req.Header.Set("User-Agent", userAgent())
	res, err := u.hc.Do(req)
	if errors.Is(context.Cause(ctx), errStalled) {
		if err == nil {
			_ = res.Body.Close()
		}
		return "", networkError(errStalled)
	}
	if err != nil {
		return "", networkError(withoutQuery(err))
	}
	defer func() { _ = res.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if etag := res.Header.Get("ETag"); res.StatusCode == http.StatusOK && etag != "" {
		return etag, nil
	}
	return "", partRefusal(res.StatusCode, answer)
}

// storageCode is the reason in S3's error document.
var storageCode = regexp.MustCompile(`<Code>([A-Za-z0-9]{1,64})</Code>`)

// partRefusal is storage's answer to a part it didn't take. Another try of
// the same URL can mend a busy or broken storage and a connection that was
// too slow (S3 calls that a 400), but not an expired signature or an upload
// that no longer exists.
func partRefusal(status int, body []byte) error {
	reason := ""
	if m := storageCode.FindSubmatch(body); m != nil {
		reason = string(m[1])
	}
	said := fmt.Sprintf("storage answered HTTP %d", status)
	if reason != "" {
		said += " (" + reason + ")"
	}
	again := status < 300 || status >= 500 || status == http.StatusTooManyRequests ||
		status == http.StatusRequestTimeout || reason == "RequestTimeout"
	if again {
		return &exitError{exitTemporary, "STORAGE", errors.New(said)}
	}
	return fmt.Errorf("%w: %s", errPartRefused, said)
}

// withoutQuery drops the query from a request error's URL. A part's URL is
// presigned, and its query holds the storage credential and signature,
// which must not end up in a CI log.
func withoutQuery(err error) error {
	if reqErr, ok := errors.AsType[*url.Error](err); ok {
		if u, perr := url.Parse(reqErr.URL); perr == nil {
			u.RawQuery = ""
			return &url.Error{Op: reqErr.Op, URL: u.String(), Err: reqErr.Err}
		}
		return &url.Error{Op: reqErr.Op, URL: "(part URL)", Err: reqErr.Err}
	}
	return err
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

// partJSON is one uploaded part, as the completion takes it.
type partJSON struct {
	Number int    `json:"number"`
	ETag   string `json:"etag"`
}

// partAttempts is how many times a part is tried before the upload fails.
// Parts are at least 16 MiB, so one flaky request shouldn't cost the whole
// upload.
const partAttempts = 4

// errPartRefused means storage rejected a part's signed URL, usually because
// it expired or the upload was aborted, so the upload starts over with new
// URLs.
var errPartRefused = errors.New("storage rejected the part's URL")

// partBackoff is the base retry delay: retry n waits n*n times this (1s,
// 4s, 9s).
var partBackoff = time.Second

// checkPlan makes sure the server's part plan covers the file exactly, in
// order, so a bad plan fails before anything is sent.
func checkPlan(size int64, up uploadJSON) error {
	if up.PartSize <= 0 || len(up.Parts) == 0 {
		return errors.New("the upload plan has no parts")
	}
	for i, p := range up.Parts {
		if p.Number != i+1 || p.URL == "" {
			return fmt.Errorf("the upload plan's part %d is malformed", i+1)
		}
	}
	if n := int64(len(up.Parts)); n*up.PartSize < size || (n-1)*up.PartSize >= size {
		return fmt.Errorf("the upload plan's %d parts of %d bytes don't cover %d bytes", n, up.PartSize, size)
	}
	return nil
}

// uploadParts PUTs each part of path to its signed URL, at most parallel at
// once, and returns the parts with their ETags in order.
func uploadParts(ctx context.Context, hc *http.Client, path string, size int64, up uploadJSON, parallel int, progress func(done int)) ([]partJSON, error) {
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
	for range max(1, parallel) {
		wg.Go(func() {
			for i := range jobs {
				p := up.Parts[i]
				off := int64(p.Number-1) * up.PartSize
				n := min(up.PartSize, size-off)
				etag, err := putPart(ctx, hc, p.URL, f, off, n)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = fmt.Errorf("part %d: %w", p.Number, err)
					cancel()
				}
				if err == nil {
					parts[i] = partJSON{Number: p.Number, ETag: etag}
					done++
					progress(done)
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

// putPart PUTs bytes off..off+n of f, retrying with growing waits, and
// returns its ETag. Each attempt reads through its own SectionReader,
// because the transport may still be reading the previous attempt's body
// when the response arrives (ReadAt on a file is safe to share).
func putPart(ctx context.Context, hc *http.Client, url string, f io.ReaderAt, off, n int64) (string, error) {
	var last error
	for attempt := range partAttempts {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt*attempt) * partBackoff):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, io.NewSectionReader(f, off, n))
		if err != nil {
			return "", err
		}
		req.ContentLength = n
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(f, off, n)), nil }
		res, err := hc.Do(req)
		if err != nil {
			last = withoutQuery(err)
			continue
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode == http.StatusOK && res.Header.Get("ETag") != "" {
			return res.Header.Get("ETag"), nil
		}
		last = fmt.Errorf("storage answered HTTP %d", res.StatusCode)
		switch res.StatusCode {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
			// An expired signature, or an upload that no longer exists:
			// retrying the same URL can't help.
			return "", errors.Join(errPartRefused, last)
		}
	}
	return "", errors.Join(errors.New("upload failed"), last)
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

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// apiClient calls the public /v1 API with a secret or restricted key.
type apiClient struct {
	base *url.URL
	key  string
	http *http.Client
	// retrying is told why a call is tried again, and after how long.
	retrying func(err error, wait time.Duration)
}

// apiError is the API's error envelope.
type apiError struct {
	Status     int           `json:"-"`
	Code       string        `json:"code"`
	Message    string        `json:"message"`
	Details    []string      `json:"details"`
	RetryAfter time.Duration `json:"-"`
}

func (e *apiError) Error() string {
	switch {
	case e.Code == "" && e.Status < 400:
		return fmt.Sprintf("the API answered with a redirect (HTTP %d), which is not followed; check AFTERGLOW_API_URL", e.Status)
	case e.Code == "":
		return fmt.Sprintf("the API answered HTTP %d", e.Status)
	case e.Code == "API_KEY_PERMISSION_MISSING":
		return fmt.Sprintf("%s: %s; publishing takes releases:read and releases:write", e.Code, e.Message)
	case len(e.Details) > 0:
		return fmt.Sprintf("%s: %s: %s", e.Code, e.Message, strings.Join(e.Details, "; "))
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// code is the API error code of err, or "".
func code(err error) string {
	if e, ok := errors.AsType[*apiError](err); ok {
		return e.Code
	}
	return ""
}

const defaultAPI = "https://api.afterglow.audio"

// newAPIClient checks the URL and the key. Neither is ever repeated in an
// error: one pasted in the other's place would end up in a CI log.
func newAPIClient(base, key string, hc *http.Client) (*apiClient, error) {
	u, err := apiURL(base)
	if err != nil {
		return nil, err
	}
	key = strings.TrimSpace(key) // a secret saved with its newline
	if key == "" {
		return nil, usageErrorf("no API key. Set AFTERGLOW_API_KEY to a secret key, or to a restricted key with releases:read and releases:write")
	}
	if strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, usageErrorf("AFTERGLOW_API_KEY has characters no key has; copy it again")
	}
	return &apiClient{base: u, key: key, http: hc, retrying: func(error, time.Duration) {}}, nil
}

func apiURL(base string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, usageErrorf("AFTERGLOW_API_URL is not a URL like %s", defaultAPI)
	}
	switch {
	case u.Scheme == "http" && !loopback(u.Hostname()):
		return nil, usageErrorf("AFTERGLOW_API_URL must use https, or the API key would travel unencrypted")
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, usageErrorf("AFTERGLOW_API_URL is not a URL like %s", defaultAPI)
	}
	return u, nil
}

// mode is the key's mode, test or live, as its prefix says it (agsk_test_,
// agrk_live_), or "".
func (c *apiClient) mode() string {
	parts := strings.SplitN(c.key, "_", 3)
	if len(parts) == 3 && (parts[1] == "test" || parts[1] == "live") {
		return parts[1]
	}
	return ""
}

// loopback reports whether host is this machine, the only place plain http
// is allowed (a local API while developing).
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// apiAttempts is how many times a call is tried, and apiWait how long the
// first wait is; each is twice the last, up to half a minute: about a
// minute and a half in all, which outlasts a deploy or a short outage.
const apiAttempts = 8

var apiWait = time.Second

// do sends method path with body as JSON (nil for none) and decodes the
// response into out (nil to discard it). A network error, a 429 and a 5xx
// are tried again. A POST carries one idempotency key through its tries, so
// one whose answer was lost isn't done twice; the API's PATCH and DELETE
// set a final state.
func (c *apiClient) do(ctx context.Context, method, path string, body, out any) error {
	return c.doWhile(ctx, method, path, body, out, func() error { return nil })
}

// doWhile is do, asking still before each new try: an error from it ends the
// tries, for a call that is only right while something holds.
func (c *apiClient) doWhile(ctx context.Context, method, path string, body, out any, still func() error) error {
	data, err := encode(body)
	if err != nil {
		return err
	}
	idempotency := idempotencyKey(method)
	for attempt := 0; ; attempt++ {
		err := c.once(ctx, method, path, idempotency, data, out)
		if attempt > 0 && method == http.MethodDelete && notFound(err) {
			return nil // the try before deleted it
		}
		if err == nil || !retryable(err) || attempt == apiAttempts-1 || ctx.Err() != nil {
			return err
		}
		wait := max(backoff(apiWait, attempt, 30), askedWait(err))
		c.retrying(err, wait)
		if err = pause(ctx, wait); err == nil {
			err = still()
		}
		if err != nil {
			return err
		}
	}
}

// idempotencyKey is a new key for a POST; the API takes them for no other.
func idempotencyKey(method string) string {
	if method == http.MethodPost {
		return rand.Text()
	}
	return ""
}

func encode(body any) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	return json.Marshal(body)
}

// askedWait is the wait the API asked for with Retry-After, up to a minute.
func askedWait(err error) time.Duration {
	if e, ok := errors.AsType[*apiError](err); ok {
		return min(e.RetryAfter, time.Minute)
	}
	return 0
}

// backoff is the wait after the given try, counted from 0: first, then twice
// the last, up to most times first.
func backoff(first time.Duration, attempt, most int) time.Duration {
	return first * time.Duration(min(1<<min(attempt, 30), most))
}

// once is one try of do.
func (c *apiClient) once(ctx context.Context, method, path, idempotency string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotency != "" {
		req.Header.Set("Idempotency-Key", idempotency)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return networkError(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return networkError(err)
	}
	if res.StatusCode >= 300 {
		return refusal(res, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("the API's answer isn't the JSON expected; check AFTERGLOW_API_URL and any proxy in between")
	}
	return nil
}

func refusal(res *http.Response, data []byte) error {
	var env struct {
		Error apiError `json:"error"`
	}
	_ = json.Unmarshal(data, &env)
	env.Error.Status = res.StatusCode
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s > 0 {
		env.Error.RetryAfter = time.Duration(min(s, 3600)) * time.Second
	}
	return &env.Error
}

// userAgent names the CLI and its version, so the API can tell which
// versions are still in use.
func userAgent() string {
	return "afterglow-cli/" + cliVersion() + " (" + runtime.GOOS + "; " + runtime.GOARCH + ")"
}

// networkError is a failure to reach the other side: temporary, unless it
// is the certificate, which no retry mends.
func networkError(err error) error {
	var cert *tls.CertificateVerificationError
	var host x509.HostnameError
	var authority x509.UnknownAuthorityError
	if errors.As(err, &cert) || errors.As(err, &host) || errors.As(err, &authority) {
		return err
	}
	return &exitError{exitTemporary, "NETWORK", err}
}

func notFound(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.Status == http.StatusNotFound
}

// retryable reports whether err is a network error, or an answer the API
// says to try again: a 429, a 5xx, or a first try that is still running.
func retryable(err error) bool {
	if e, ok := errors.AsType[*apiError](err); ok {
		return e.Status == http.StatusTooManyRequests || e.Status >= 500 || e.Code == "IDEMPOTENCY_KEY_IN_USE"
	}
	e, ok := errors.AsType[*exitError](err)
	return ok && e.exit == exitTemporary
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

// JSON types for the API responses the CLI reads.

type artifactJSON struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Arch     string `json:"arch"`
	FileName string `json:"file_name"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	State    string `json:"state"`
	Failure  string `json:"failure"`
	Sparkle  string `json:"sparkle_signature"`
}

type releaseJSON struct {
	ID          string         `json:"id"`
	ProductID   string         `json:"product_id"`
	Version     string         `json:"version"`
	Channel     string         `json:"channel"`
	State       string         `json:"state"`
	Notes       string         `json:"notes"`
	ReleaseDate time.Time      `json:"release_date"`
	Public      bool           `json:"public"`
	Waiting     bool           `json:"public_waiting"`
	Artifacts   []artifactJSON `json:"artifacts"`
}

type partURLJSON struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

type uploadJSON struct {
	UploadID string        `json:"upload_id"`
	PartSize int64         `json:"part_size"`
	Parts    []partURLJSON `json:"parts"`
}

type uploadAnswer struct {
	Artifact artifactJSON `json:"artifact"`
	Upload   uploadJSON   `json:"upload"`
}

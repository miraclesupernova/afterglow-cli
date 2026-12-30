package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHelp(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{}, {"help"}, {"-h"}, {"--help"}, {"release", "-h"}, {"release", "publish", "-h"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 0 || out.Len()+errOut.Len() == 0 {
			t.Errorf("%v = %d\n%s%s", args, code, out.String(), errOut.String())
		}
		if strings.Contains(errOut.String(), "help requested") {
			t.Errorf("%v reported an error: %s", args, errOut.String())
		}
	}
}

func TestVersion(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if code := run([]string{"version"}, &out, io.Discard); code != 0 || !strings.HasPrefix(out.String(), "afterglow ") {
		t.Fatalf("version = %d %q", code, out.String())
	}
}

// The API key never travels over plain http, except to this machine.
func TestAPIURLScheme(t *testing.T) {
	t.Parallel()
	for base, ok := range map[string]bool{
		"https://api.afterglow.audio": true,
		"http://127.0.0.1:8080":       true,
		"http://localhost:8080":       true,
		"http://[::1]:8080":           true,
		"http://api.afterglow.audio":  false,
		"http://10.0.0.5":             false,
		"ftp://api.afterglow.audio":   false,
	} {
		if _, err := newAPIClient(base, "agsk_test_key", http.DefaultClient); (err == nil) != ok {
			t.Errorf("%s: %v", base, err)
		}
	}
}

// A redirect is not followed: the key must not reach another host.
func TestNoRedirects(t *testing.T) {
	t.Parallel()
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("followed a redirect, with Authorization %q", r.Header.Get("Authorization"))
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/releases", http.StatusFound)
	}))
	defer api.Close()
	c, err := newAPIClient(api.URL, "agsk_test_key", httpClient())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.do(t.Context(), http.MethodGet, "/v1/releases", nil, nil); err == nil {
		t.Fatal("a redirect was taken as success")
	}
}

// A part's presigned URL carries a credential: it stays out of errors.
func TestPartURLStaysOutOfErrors(t *testing.T) {
	t.Parallel()
	err := withoutQuery(&url.Error{Op: "Put", URL: "https://bucket.example/obj?X-Amz-Credential=AKIA123&X-Amz-Signature=abc", Err: errors.New("connection reset")})
	if strings.Contains(err.Error(), "AKIA123") || strings.Contains(err.Error(), "abc") || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("error = %v", err)
	}
	// Through the upload itself: a part that can't connect.
	f := filepath.Join(t.TempDir(), "x.pkg")
	if err := os.WriteFile(f, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, _ := os.Open(f)
	defer func() { _ = h.Close() }()
	_, perr := quiet(http.DefaultClient).put(t.Context(), partURLJSON{1, "http://127.0.0.1:1/obj?X-Amz-Signature=secretsig"}, h, 0, 3)
	if perr == nil || strings.Contains(perr.Error(), "secretsig") {
		t.Fatalf("part error = %v", perr)
	}
}

// quiet is an uploader that says nothing.
func quiet(hc *http.Client) uploader {
	return uploader{hc: hc, parallel: 2, stall: time.Minute, progress: func(int) {}, retrying: func(int, error, time.Duration) {}}
}

func TestCheckPlan(t *testing.T) {
	t.Parallel()
	plan := func(size int64, numbers ...int) uploadJSON {
		up := uploadJSON{PartSize: size}
		for _, n := range numbers {
			up.Parts = append(up.Parts, partURLJSON{n, "https://bucket.example/p"})
		}
		return up
	}
	for name, c := range map[string]struct {
		size int64
		up   uploadJSON
		ok   bool
	}{
		"exact":             {32, plan(16, 1, 2), true},
		"short last part":   {20, plan(16, 1, 2), true},
		"too few parts":     {40, plan(16, 1, 2), false},
		"one part too many": {16, plan(16, 1, 2), false},
		"out of order":      {32, plan(16, 2, 1), false},
		"no part size":      {32, plan(0, 1, 2), false},
		"no parts":          {32, plan(16), false},
		"plain http":        {16, uploadJSON{PartSize: 16, Parts: []partURLJSON{{1, "http://bucket.example/p"}}}, false},
		"to this machine":   {16, uploadJSON{PartSize: 16, Parts: []partURLJSON{{1, "http://127.0.0.1:9002/p"}}}, true},
	} {
		if err := checkPlan(c.size, c.up); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A bad plan fails before anything is sent.
func TestUploadChecksThePlan(t *testing.T) {
	t.Parallel()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("ETag", `"e"`)
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "x.pkg")
	if err := os.WriteFile(f, bytes.Repeat([]byte("a"), 40), 0o600); err != nil {
		t.Fatal(err)
	}
	up := uploadJSON{PartSize: 16, Parts: []partURLJSON{{1, srv.URL + "/p1"}}}
	if _, err := quiet(srv.Client()).send(t.Context(), f, 40, up); err == nil || calls != 0 {
		t.Fatalf("a plan short of the file: %v after %d calls", err, calls)
	}
}

// An upload storage no longer knows (404) or a malformed request (400) is
// started over, like an expired URL (403), rather than retried.
func TestPartRefusals(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "x.pkg")
	if err := os.WriteFile(f, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, _ := os.Open(f)
	defer func() { _ = h.Close() }()
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(status)
		}))
		_, err := quiet(srv.Client()).put(t.Context(), partURLJSON{1, srv.URL + "/obj"}, h, 0, 3)
		srv.Close()
		if !errors.Is(err, errPartRefused) || calls != 1 {
			t.Errorf("HTTP %d: %v after %d calls", status, err, calls)
		}
	}
}

// A key pasted in place of the key file's path isn't printed back.
func TestSparkleKeyPathNotEchoed(t *testing.T) {
	t.Parallel()
	_, err := sparkleKey("c2VjcmV0c2VjcmV0c2VjcmV0", func(string) string { return "" })
	if err == nil || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Fatalf("error = %v", err)
	}
}

// Hashing stops when the run is canceled (Ctrl-C).
func TestHashStopsWhenCanceled(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "x.pkg")
	if err := os.WriteFile(f, bytes.Repeat([]byte("a"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := hashFile(ctx, f); !errors.Is(err, context.Canceled) {
		t.Fatalf("hash after cancel = %v", err)
	}
	if n, sum, err := hashFile(t.Context(), f); err != nil || n != 1<<20 || len(sum) != 64 {
		t.Fatalf("hash = %d %s %v", n, sum, err)
	}
}

// A published release counts as the same only with the same file names, and
// nothing beside them unless --keep-others.
func TestDifference(t *testing.T) {
	t.Parallel()
	in := installer{name: "Meridian 1.4.pkg", platform: "macos", arch: "universal", sha256: "ab", size: 3}
	mac := artifactJSON{Platform: "macos", Arch: "universal", FileName: "Meridian 1.4.pkg", SHA256: "ab", Size: 3, State: "uploaded"}
	win := artifactJSON{Platform: "windows", Arch: "x64", FileName: "Meridian.exe", State: "uploaded"}
	change := func(f func(*artifactJSON)) []artifactJSON { a := mac; f(&a); return []artifactJSON{a} }
	for name, c := range map[string]struct {
		holds []artifactJSON
		keep  bool
		want  string
	}{
		"the same":          {[]artifactJSON{mac}, false, ""},
		"renamed":           {change(func(a *artifactJSON) { a.FileName = "M.pkg" }), false, "is M.pkg, not"},
		"another build":     {change(func(a *artifactJSON) { a.SHA256 = "cd" }), false, "another build"},
		"another signature": {change(func(a *artifactJSON) { a.Sparkle = "s" }), false, "Sparkle"},
		"still checking":    {change(func(a *artifactJSON) { a.State = "verifying" }), false, "not uploaded"},
		"missing":           {[]artifactJSON{win}, true, "no installer for macos/universal"},
		"one more":          {[]artifactJSON{mac, win}, false, "also has Meridian.exe"},
		"one more, kept":    {[]artifactJSON{mac, win}, true, ""},
	} {
		p := publisher{opts: publishOptions{keepOthers: c.keep}}
		if got := p.difference(releaseJSON{Artifacts: c.holds}, []installer{in}); (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// The release the API returns must be the version asked for.
func TestReleaseVersionChecked(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"rel_1","version":"1.0.0","state":"draft"}]}`)
	}))
	defer srv.Close()
	c, err := newAPIClient(srv.URL, "agsk_test_key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	p := publisher{api: c, say: func(string, ...any) {}, opts: publishOptions{product: "prd_1", version: "2.0.0"}}
	if _, err := p.release(t.Context()); err == nil {
		t.Fatal("another version's release was used")
	}
}

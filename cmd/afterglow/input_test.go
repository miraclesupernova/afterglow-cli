package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What is wrong with the command is said before a file is read or a call
// made (there is no API here), with exit code 2.
func TestInputIsCheckedFirst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pkg, empty := filepath.Join(dir, "M.pkg"), filepath.Join(dir, "E.exe")
	if os.WriteFile(pkg, []byte("x"), 0o600) != nil || os.WriteFile(empty, nil, 0o600) != nil || os.WriteFile(filepath.Join(dir, "M.bin"), []byte("x"), 0o600) != nil || os.Mkdir(filepath.Join(dir, "D.pkg"), 0o700) != nil {
		t.Fatal("setup")
	}
	v := []string{"--version", "1.0.0"}
	for want, args := range map[string][]string{
		"--version must be like 1.4.0":    {"--version", "v1.0.0", pkg},
		"without a v before it or a +":    {"--version", "1.0.0+7", pkg},
		"--version is required":           {pkg},
		"--channel must be":               append(v, "--channel", "nightly", pkg),
		"can only be on the beta channel": {"--version", "1.0.0-rc.1", "--channel", "stable", pkg},
		"--date must be":                  append(v, "--date", "2026-13-01", pkg),
		"--notes-file":                    append(v, "--notes-file", filepath.Join(dir, "none"), pkg),
		"--parallel must be 1 to 32":      append(v, "--parallel", "0", pkg),
		"flags before the installers":     append(v, pkg, "--draft"),
		"at least one installer":          v,
		"is empty":                        append(v, pkg, empty),
		"is not a file":                   append(v, filepath.Join(dir, "D.pkg")),
		"matches no file":                 append(v, filepath.Join(dir, "*.dmg")),
		"takes no files":                  append(v, "--existing-draft", pkg),
		"--keep-others goes with --draft": append(v, "--keep-others", pkg),
		"installers and archives only":    append(v, "--public", pkg, pkg+"@linux", filepath.Join(dir, "M.bin")+"@windows"),
		"can't go with":                   append(v, "--existing-draft", "--draft"),
		"not defined: --nope":             append(v, "--nope", pkg),
	} {
		var out, errOut bytes.Buffer
		env := map[string]string{"AFTERGLOW_API_KEY": "agsk_test_x", "AFTERGLOW_API_URL": "http://127.0.0.1:1"}
		code := runRelease(t.Context(), append([]string{"publish", "--product", "prd_1"}, args...), func(k string) string { return env[k] }, http.DefaultClient, &out, &errOut)
		if code != 2 || !strings.Contains(errOut.String(), want) || strings.Count(errOut.String(), "\n") != 1 {
			t.Errorf("%q: exit %d, %q", want, code, errOut.String())
		}
	}
	tag := map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REF_TYPE": "tag", "GITHUB_REF_NAME": "plugin-v1.4.0"}
	if _, err := parseOptions([]string{"--product", "p", pkg}, func(k string) string { return tag[k] }); err == nil || !strings.Contains(err.Error(), "pass --version") {
		t.Errorf("a tag that isn't a version: %v", err)
	}
}

// The CLI takes exactly the versions the API does.
func TestVersionPattern(t *testing.T) {
	t.Parallel()
	for v, ok := range map[string]bool{
		"1.4.0": true, "0.0.0": true, "2.0.0-beta.2": true, "1.0.0-0a": true, "1.0.0--": true, "1.0.0-x.0": true, "999999999.0.0": true,
		"1.4": false, "01.0.0": false, "1.0.0-": false, "1.0.0-01": false, "1.0.0-a..b": false, "1.0.0+1": false, "v1.0.0": false, "1000000000.0.0": false, "1.0.0\n": false,
	} {
		if versionPattern.MatchString(v) != ok {
			t.Errorf("%q: %t", v, !ok)
		}
	}
}

// cmd.exe and PowerShell leave * to the program. The target after a pattern
// holds for each file.
func TestPatternsTheShellLeft(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "My Builds")
	_ = os.Mkdir(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "Meridian 1.exe"), []byte("x"), 0o600)
	got, err := parseInstallers([]string{filepath.Join(dir, "*.exe") + "@windows/arm64"})
	if err != nil || len(got) != 1 || got[0].name != "Meridian 1.exe" || got[0].arch != "arm64" {
		t.Fatalf("%+v %v", got, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "Meridian 2.exe"), []byte("x"), 0o600)
	if _, err := parseInstallers([]string{filepath.Join(dir, "*.exe")}); err == nil || !strings.Contains(err.Error(), "one installer per platform") {
		t.Fatalf("two for one platform: %v", err)
	}
}

// A key pasted where something else belongs isn't printed, nor one with
// something wrong in it.
func TestKeysStayOutOfErrors(t *testing.T) {
	t.Parallel()
	const key = "agsk_live_not-a-real-key"
	for _, c := range [][2]string{
		{key, "agsk_test_x"},
		{"https://x:" + key + "@api.example", "k"},
		{"https://api.example/?k=" + key, "k"},
		{"http://" + key, "k"},
		{defaultAPI, key + "\nx"},
		{defaultAPI, key + "é"},
	} {
		_, err := newAPIClient(c[0], c[1], http.DefaultClient)
		if err == nil || strings.Contains(err.Error(), "not-a-real") {
			t.Errorf("%q: %v", c, err)
		}
	}
	if c, err := newAPIClient(defaultAPI+"/", " "+key+"\r\n", http.DefaultClient); err != nil || c.key != key || c.mode() != "live" {
		t.Errorf("a key with its newline: %v", err)
	}
	var out, errOut bytes.Buffer
	env := map[string]string{"AFTERGLOW_CONTENT_KEY": keyText(1)}
	if code := runContent([]string{"seal", "--out", filepath.Join(t.TempDir(), "o"), keyText(2)}, func(k string) string { return env[k] }, &out, &errOut); code != 2 || strings.Contains(errOut.String(), keyText(2)[5:20]) {
		t.Errorf("a content key as the file: %d %s", code, errOut.String())
	}
}

// Nothing in an error can start a line GitHub's runner reads as a command.
func TestErrorsAreOneLine(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	printError(&b, usageErrorf("%s: bad", "x\n::error::pwned\r\x1b[2J"))
	if got := b.String(); strings.Count(got, "\n") != 1 || strings.ContainsAny(got, "\r\x1b") {
		t.Fatalf("%q", got)
	}
}

// S3 calls a connection that was too slow a 400: it is tried again, where
// other 4xx mean the URL is no good.
func TestPartRefusalReasons(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status int
		body   string
		again  bool
	}{
		{400, "<Error><Code>RequestTimeout</Code></Error>", true},
		{400, "<Error><Code>InvalidArgument</Code></Error>", false},
		{403, "<Error><Code>AccessDenied</Code></Error>", false},
		{413, "", false},
		{301, "", false},
		{429, "", true},
		{500, "", true},
		{503, "<Code>SlowDown</Code>", true},
		{200, "", true},
	} {
		if err := partRefusal(c.status, []byte(c.body)); retryable(err) != c.again {
			t.Errorf("%d %s: again=%t", c.status, c.body, !c.again)
		}
	}
}

// The waits outlast a deploy: a minute and a half for a call, four minutes
// for a part.
func TestBackoff(t *testing.T) {
	t.Parallel()
	total := func(tries, most int) (sum time.Duration) {
		for i := range tries - 1 {
			sum += backoff(time.Second, i, most)
		}
		return sum
	}
	if api, part := total(apiAttempts, 30), total(partAttempts, 60); api != 91*time.Second || part != 243*time.Second {
		t.Fatalf("api %s, part %s", api, part)
	}
}

// Every help prints to stdout, with each flag.
func TestHelpListsTheFlags(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"release", "-h"}, {"release", "publish", "--help"}, {"content", "seal", "-h"}, {"content", "help"}} {
		var out, errOut bytes.Buffer
		want := "--json"
		if code := run(args, &out, &errOut); code != 0 || !strings.Contains(out.String(), want) || errOut.Len() != 0 {
			t.Errorf("%v = %d %q %q", args, code, out.String(), errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"content", "seal", "in.bin", "--out", "x"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "flags before the file") {
		t.Errorf("flags last = %d %q", code, errOut.String())
	}
}

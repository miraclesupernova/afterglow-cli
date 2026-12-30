package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const releaseUsage = `usage: afterglow release publish --product prd_... [--version 1.4.0] [flags] INSTALLER...

Uploads each installer and publishes the release. If it is interrupted, run
the same command again: installers already uploaded with the same SHA-256 are
kept, and the others are uploaded or replaced. An installer that was only
partly uploaded is sent again from the start.

A draft keeps the channel, notes, date and --public it has, unless they are
given again. The release ends up with exactly the installers given. To upload from
several jobs, run each with --draft --keep-others, then publish the draft
once with --existing-draft.

The platform comes from the file extension: .pkg and .dmg are macos, .exe
and .msi are windows, .deb, .rpm and .AppImage are linux. For other files,
or to set the architecture, add @platform[/arch] after the path, for
example "Meridian.zip@macos" or "Meridian.exe@windows/arm64". A path with *
or ? that the shell left as it is, as on Windows, is matched here.

environment:
  AFTERGLOW_API_KEY      a secret key, or a restricted key with releases:read
                         and releases:write
  AFTERGLOW_API_URL      the API, https://api.afterglow.audio by default
  AFTERGLOW_SPARKLE_KEY  the Sparkle private key itself, in base64 (for CI);
                         --sparkle-key, which takes a file, wins over it

--version is required, except in a GitHub Actions run for a pushed tag,
where it defaults to the tag without its leading "v" (v1.4.0 gives 1.4.0).

exit codes:
  0    done
  1    failed for another reason, such as an installer's check
  2    the command, a file or a value is wrong
  3    the API key was refused, or lacks a permission
  4    the release or the storage quota doesn't allow it
  5    a temporary failure: run the same command again
  130  interrupted

flags:`

// installer is one file to upload and its metadata.
type installer struct {
	path, name, platform, arch, sha256 string
	size                               int64
	sparkle                            string // macOS: the Sparkle EdDSA signature, base64
}

// fields are what the API is told of the installer.
func (in *installer) fields() map[string]any {
	body := map[string]any{"platform": in.platform, "arch": in.arch, "file_name": in.name, "size": in.size, "sha256": in.sha256}
	if in.sparkle != "" {
		body["sparkle_signature"] = in.sparkle
	}
	return body
}

// fileNamePattern matches the names the API accepts, so a bad name fails
// before anything is uploaded.
var fileNamePattern = regexp.MustCompile(`^[A-Za-z0-9_()-][A-Za-z0-9 ._()-]{0,199}$`)

// targetPattern is "@platform[/arch]" without its "@".
var targetPattern = regexp.MustCompile(`^(macos|windows|linux)(/(universal|x64|arm64))?$`)

// targetLike is what a mistyped target looks like ("@macOS", "@macos/ppc"),
// so it is reported, not taken as part of the file's path.
var targetLike = regexp.MustCompile(`^[A-Za-z]+(/[A-Za-z0-9]+)?$`)

var platformByExt = map[string]string{
	".pkg": "macos", ".dmg": "macos", ".exe": "windows", ".msi": "windows",
	".deb": "linux", ".rpm": "linux", ".appimage": "linux",
}

// publicTypes are the files a public release may hold, as the API has them.
var publicTypes = []string{".pkg", ".dmg", ".exe", ".msi", ".deb", ".rpm", ".appimage", ".zip", ".tar.gz", ".tgz"}

// checkPublic refuses what the API would, before the draft is touched.
func checkPublic(files []installer) error {
	for i := range files {
		name := strings.ToLower(files[i].name)
		if !slices.ContainsFunc(publicTypes, func(ext string) bool { return strings.HasSuffix(name, ext) }) {
			return usageErrorf("%s: a public release takes installers and archives only (.pkg, .dmg, .exe, .msi, .deb, .rpm, .AppImage, .zip, .tar.gz or .tgz)", files[i].name)
		}
	}
	return nil
}

// maxInstaller is the largest installer the API takes.
const maxInstaller = 50 << 30

// parseInstallers reads each "path[@platform[/arch]]", matching a pattern
// the shell left alone, and checks what can be checked without reading the
// files. A release holds one installer per platform and architecture.
func parseInstallers(args []string) ([]installer, error) {
	var files []installer
	seen := map[string]string{}
	for _, arg := range args {
		path, target, err := splitTarget(arg)
		if err != nil {
			return nil, err
		}
		paths, err := expand(path)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			in, err := parseInstaller(path, target)
			if err != nil {
				return nil, err
			}
			key := in.platform + "/" + in.arch
			if other, dup := seen[key]; dup {
				return nil, usageErrorf("%s and %s are both for %s: a release holds one installer per platform and architecture", other, in.path, key)
			}
			seen[key] = in.path
			files = append(files, in)
		}
	}
	return files, nil
}

// expand matches a path with * or ?, which no installer's name may hold:
// cmd.exe and PowerShell hand them over as typed.
func expand(path string) ([]string, error) {
	if !strings.ContainsAny(path, "*?") {
		return []string{path}, nil
	}
	found, err := filepath.Glob(path)
	if err != nil || len(found) == 0 {
		return nil, usageErrorf("%s matches no file", path)
	}
	return found, nil
}

// parseInstaller is the file at path for target, or for the platform its
// extension names, on every architecture.
func parseInstaller(path, target string) (installer, error) {
	in := installer{path: path, name: filepath.Base(path), arch: "universal"}
	if target != "" {
		platform, arch, ok := strings.Cut(target, "/")
		in.platform = platform
		if ok {
			in.arch = arch
		}
	} else {
		in.platform = platformByExt[strings.ToLower(filepath.Ext(path))]
	}
	if in.platform == "" {
		return installer{}, usageErrorf("%s: can't tell the platform from the extension; add @macos, @windows or @linux", path)
	}
	if !fileNamePattern.MatchString(in.name) || strings.HasSuffix(in.name, ".") || strings.HasSuffix(in.name, " ") {
		return installer{}, usageErrorf("%s: file names may contain only letters, digits, spaces and . _ - ( ), up to 200 characters, because customers download the file under this name", path)
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return installer{}, usageErrorf("%w", err)
	case !info.Mode().IsRegular():
		return installer{}, usageErrorf("%s is not a file; package it as an installer or an archive", path)
	case info.Size() == 0:
		return installer{}, usageErrorf("%s is empty", path)
	case info.Size() > maxInstaller:
		return installer{}, usageErrorf("%s is over 50 GiB, the most an installer may be", path)
	}
	in.size = info.Size()
	return in, nil
}

// splitTarget splits "path@platform[/arch]". Only text after the last "@"
// can be a target, so "builds@2/x.pkg" stays a path, and a mistyped target
// is an error.
func splitTarget(arg string) (path, target string, err error) {
	at := strings.LastIndex(arg, "@")
	switch {
	case at >= 0 && targetPattern.MatchString(arg[at+1:]):
		return arg[:at], arg[at+1:], nil
	case at >= 0 && targetLike.MatchString(arg[at+1:]):
		return "", "", usageErrorf("%s: @%s is not a valid target; use @macos, @windows or @linux, optionally followed by /universal, /x64 or /arm64", arg[:at], arg[at+1:])
	}
	return arg, "", nil
}

// hashFile returns the file's size and SHA-256 in hex. It stops when ctx is
// canceled, so Ctrl-C works while a large installer is being hashed.
func hashFile(ctx context.Context, path string) (int64, string, error) {
	f, err := os.Open(path) // G304: the file the user asked to upload
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, ctxReader{ctx, f})
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// ctxReader stops reading once its context is canceled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// readInstallers hashes each installer and, when key is set, signs the macOS
// ones.
func (p publisher) readInstallers(ctx context.Context, files []installer, key ed25519.PrivateKey) error {
	signed := false
	for i := range files {
		in := &files[i]
		if in.size >= 1<<30 {
			p.say("%s: reading %s...", in.name, size(in.size))
		}
		var err error
		if in.size, in.sha256, err = hashFile(ctx, in.path); err != nil {
			return err
		}
		if key != nil && in.platform == "macos" {
			if in.sparkle, err = signForSparkle(ctx, key, in.path); err != nil {
				return err
			}
			signed = true
		}
	}
	if key != nil && !signed && !p.opts.existingDraft {
		p.say("A Sparkle key is set, but there is no macOS installer to sign.")
	}
	return nil
}

// runRelease is "afterglow release ...".
func runRelease(ctx context.Context, args []string, getenv func(string) string, hc *http.Client, stdout, stderr io.Writer) int {
	if len(args) > 0 && isHelp(args[0]) {
		args = []string{"publish", "-h"}
	}
	if len(args) == 0 || args[0] != "publish" {
		printError(stderr, errors.New(`the command is "afterglow release publish" (add -h for its flags)`))
		return exitUsage
	}
	o, err := parseOptions(args[1:], getenv)
	if errors.Is(err, flag.ErrHelp) {
		var unused publishOptions
		printHelp(stdout, releaseUsage, publishFlags(&unused, new(string), new(string), new(bool)))
		return exitOK
	}
	p := publisher{hc: hc, opts: o, say: func(format string, a ...any) { _, _ = fmt.Fprintf(stderr, format+"\n", a...) }}
	var r releaseJSON
	said, mode := "", ""
	if err == nil {
		r, said, err = p.run(ctx, getenv)
	}
	if p.api != nil {
		mode = p.api.mode()
	}
	return finish(ctx, o.json, stdout, stderr, releaseResult(&r, mode), said, err)
}

// run checks the files, the keys and the API's address before it reads or
// sends anything, then publishes.
func (p *publisher) run(ctx context.Context, getenv func(string) string) (releaseJSON, string, error) {
	files, err := parseInstallers(p.opts.files)
	if err != nil {
		return releaseJSON{}, "", err
	}
	if p.opts.public != nil && *p.opts.public {
		if err := checkPublic(files); err != nil {
			return releaseJSON{}, "", err
		}
	}
	base := getenv("AFTERGLOW_API_URL")
	if base == "" {
		base = defaultAPI
	}
	if p.api, err = newAPIClient(base, getenv("AFTERGLOW_API_KEY"), p.hc); err != nil {
		return releaseJSON{}, "", err
	}
	p.api.retrying = func(err error, wait time.Duration) {
		p.say("%s; trying again in %s.", oneLine(err.Error()), wait)
	}
	key, err := sparkleKey(p.opts.sparkleKey, getenv)
	if err != nil {
		return releaseJSON{}, "", err
	}
	if err := p.readInstallers(ctx, files, key); err != nil {
		return releaseJSON{}, "", err
	}
	return p.publish(ctx, files)
}

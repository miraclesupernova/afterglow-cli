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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const releaseUsage = `usage: afterglow release publish --product prd_... [--version 1.4.0] [flags] INSTALLER...

Uploads each installer and publishes the release. If the upload is
interrupted, run the same command again: installers already uploaded with
the same SHA-256 are kept, and the others are uploaded or replaced.

The platform comes from the file extension: .pkg and .dmg are macos, .exe
and .msi are windows, .deb, .rpm and .AppImage are linux. For other files,
or to set the architecture, add @platform[/arch] after the path, for
example "Meridian.zip@macos" or "Meridian.exe@windows/arm64".

environment:
  AFTERGLOW_API_KEY      a secret key, or a restricted key with releases:write
  AFTERGLOW_API_URL      the API, https://api.afterglow.audio by default
  AFTERGLOW_SPARKLE_KEY  the Sparkle private key itself, in base64 (for CI);
                         --sparkle-key, which takes a file, wins over it

--version is required, except in a GitHub Actions run for a pushed tag,
where it defaults to the tag without its leading "v" (v1.4.0 gives 1.4.0).

flags:`

// installer is one file to upload and its metadata.
type installer struct {
	path, name, platform, arch, sha256 string
	size                               int64
	sparkle                            string // macOS: the Sparkle EdDSA signature, base64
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

// parseInstaller reads "path[@platform[/arch]]" and hashes the file.
func parseInstaller(ctx context.Context, arg string) (installer, error) {
	in, err := parseTarget(arg)
	if err != nil {
		return installer{}, err
	}
	if !fileNamePattern.MatchString(in.name) || strings.HasSuffix(in.name, ".") || strings.HasSuffix(in.name, " ") {
		return installer{}, fmt.Errorf("%s: file names may contain only letters, digits, spaces and . _ - ( ), because customers download the file under this name", in.path)
	}
	in.size, in.sha256, err = hashFile(ctx, in.path)
	return in, err
}

// parseTarget reads the path and where the installer runs: "@platform[/arch]",
// or the platform its extension names, on every architecture.
func parseTarget(arg string) (installer, error) {
	path, target, err := splitTarget(arg)
	if err != nil {
		return installer{}, err
	}
	in := installer{path: path, name: filepath.Base(path), arch: "universal"}
	if target != "" {
		in.platform, in.arch, _ = strings.Cut(target, "/")
		if in.arch == "" {
			in.arch = "universal"
		}
	} else {
		in.platform = platformByExt[strings.ToLower(filepath.Ext(path))]
	}
	if in.platform != "macos" && in.platform != "windows" && in.platform != "linux" {
		return installer{}, fmt.Errorf("%s: can't tell the platform from the extension; add @macos, @windows or @linux", path)
	}
	if in.arch != "universal" && in.arch != "x64" && in.arch != "arm64" {
		return installer{}, fmt.Errorf("%s: the architecture must be universal, x64 or arm64", path)
	}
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
		return "", "", fmt.Errorf("%s: @%s is not a valid target; use @macos, @windows or @linux, optionally followed by /universal, /x64 or /arm64", arg[:at], arg[at+1:])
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

// publishOptions are release publish's flags.
type publishOptions struct {
	product, version, channel, notesFile, date, api, sparkleKey string
	draft, public                                               bool
	parallel                                                    int
}

func parsePublish(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) (publishOptions, []installer, error) {
	fs := flag.NewFlagSet("release publish", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, releaseUsage); fs.PrintDefaults() }
	var o publishOptions
	fs.StringVar(&o.product, "product", "", "the product's ID (prd_...)")
	fs.StringVar(&o.version, "version", "", "the release's version, such as 1.4.0 or 2.0.0-beta.1")
	fs.StringVar(&o.channel, "channel", "", "stable or beta (default: stable, beta for a pre-release)")
	fs.StringVar(&o.notesFile, "notes-file", "", "a plain text file of release notes")
	fs.StringVar(&o.date, "date", "", "the date compiled into the build, YYYY-MM-DD (default: today)")
	fs.BoolVar(&o.draft, "draft", false, "upload, but leave the release as a draft")
	fs.BoolVar(&o.public, "public", false, "let anyone download it from the product's public links, and plugins in trial (for a trial's installers)")
	fs.IntVar(&o.parallel, "parallel", 4, "how many parts to upload at once")
	fs.StringVar(&o.sparkleKey, "sparkle-key", "", "a file holding the Sparkle EdDSA private key (generate_keys -x), to sign macOS installers for Sparkle")
	o.api = getenv("AFTERGLOW_API_URL")
	if o.api == "" {
		o.api = "https://api.afterglow.audio"
	}
	if err := fs.Parse(args); err != nil {
		return o, nil, err
	}
	if o.version == "" {
		o.version = tagVersion(getenv)
	}
	if o.product == "" || o.version == "" || fs.NArg() == 0 {
		fs.Usage()
		return o, nil, errors.New("--product, --version and at least one installer are required")
	}
	key, err := sparkleKey(o.sparkleKey, getenv)
	if err != nil {
		return o, nil, err
	}
	files, err := readInstallers(ctx, fs.Args(), key)
	return o, files, err
}

// readInstallers hashes each installer and, when key is set, signs the macOS
// ones. A release holds one installer per platform and architecture.
func readInstallers(ctx context.Context, args []string, key ed25519.PrivateKey) ([]installer, error) {
	var files []installer
	seen := map[string]string{}
	for _, arg := range args {
		in, err := parseInstaller(ctx, arg)
		if err != nil {
			return nil, err
		}
		if key != nil && in.platform == "macos" {
			if in.sparkle, err = signForSparkle(ctx, key, in.path); err != nil {
				return nil, err
			}
		}
		target := in.platform + "/" + in.arch
		if other, dup := seen[target]; dup {
			return nil, fmt.Errorf("%s and %s are both for %s: a release holds one installer per platform and architecture", other, in.path, target)
		}
		seen[target] = in.path
		files = append(files, in)
	}
	return files, nil
}

// tagVersion returns the pushed tag without its leading "v" when running in
// GitHub Actions for a tag, and "" otherwise. The server checks that it is a
// semantic version.
func tagVersion(getenv func(string) string) string {
	if getenv("GITHUB_ACTIONS") != "true" || getenv("GITHUB_REF_TYPE") != "tag" {
		return ""
	}
	return strings.TrimPrefix(getenv("GITHUB_REF_NAME"), "v")
}

// runRelease is "afterglow release ...".
func runRelease(ctx context.Context, args []string, getenv func(string) string, hc *http.Client, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, _ = fmt.Fprintln(stdout, releaseUsage)
		return 0
	}
	if len(args) == 0 || args[0] != "publish" {
		_, _ = fmt.Fprintln(stderr, `usage: afterglow release publish ... (run "afterglow release publish -h" for its flags)`)
		return 2
	}
	o, files, err := parsePublish(ctx, args[1:], getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "afterglow:", err)
		return 2
	}
	api, err := newAPIClient(o.api, getenv("AFTERGLOW_API_KEY"), hc)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "afterglow:", err)
		return 2
	}
	p := publisher{api: api, hc: hc, out: stdout, opts: o}
	if err := p.publish(ctx, files); err != nil {
		_, _ = fmt.Fprintln(stderr, "afterglow:", err)
		return 1
	}
	return 0
}

// publisher runs one release publish.
type publisher struct {
	api  *apiClient
	hc   *http.Client
	out  io.Writer
	opts publishOptions
}

func (p publisher) say(format string, a ...any) { _, _ = fmt.Fprintf(p.out, format+"\n", a...) }

// release returns the existing release for this version, or creates a
// draft.
func (p publisher) release(ctx context.Context) (releaseJSON, error) {
	var list struct {
		Data []releaseJSON `json:"data"`
	}
	q := url.Values{"product_id": {p.opts.product}, "version": {p.opts.version}}
	if err := p.api.do(ctx, http.MethodGet, "/v1/releases?"+q.Encode(), nil, &list); err != nil {
		return releaseJSON{}, err
	}
	if len(list.Data) > 1 || (len(list.Data) == 1 && list.Data[0].Version != p.opts.version) {
		return releaseJSON{}, fmt.Errorf("the API answered with a release other than %s", p.opts.version)
	}
	body, err := p.releaseBody()
	if err != nil {
		return releaseJSON{}, err
	}
	var r releaseJSON
	if len(list.Data) == 1 {
		r = list.Data[0]
		switch {
		case r.State == "draft" && len(body) > 0:
			err = p.api.do(ctx, http.MethodPatch, "/v1/releases/"+r.ID, body, &r)
		case r.State == "published" && p.opts.public && !r.Public: // only public changes once published
			err = p.api.do(ctx, http.MethodPatch, "/v1/releases/"+r.ID, map[string]any{"public": true}, &r)
		}
		return r, err
	}
	body["product_id"], body["version"] = p.opts.product, p.opts.version
	err = p.api.do(ctx, http.MethodPost, "/v1/releases", body, &r)
	return r, err
}

// releaseBody holds the release's channel, notes, date and public, as given.
func (p publisher) releaseBody() (map[string]any, error) {
	body := map[string]any{}
	if p.opts.public {
		body["public"] = true
	}
	if p.opts.channel != "" {
		body["channel"] = p.opts.channel
	}
	if p.opts.notesFile != "" {
		notes, err := os.ReadFile(p.opts.notesFile)
		if err != nil {
			return nil, err
		}
		body["notes"] = string(notes)
	}
	if p.opts.date != "" {
		d, err := time.Parse(time.DateOnly, p.opts.date)
		if err != nil {
			return nil, fmt.Errorf("--date %q is not YYYY-MM-DD", p.opts.date)
		}
		body["release_date"] = d
	}
	return body, nil
}

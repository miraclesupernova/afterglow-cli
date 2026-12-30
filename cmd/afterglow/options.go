package main

import (
	"bytes"
	"flag"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// publishOptions are release publish's flags, checked: everything that can
// be found wrong without the network is found before a file is read.
type publishOptions struct {
	product, version, channel, sparkleKey string
	notes                                 *string    // nil: not given
	date                                  *time.Time // nil: not given
	public                                *bool      // nil: not given
	draft, keepOthers, existingDraft      bool
	parallel                              int
	json                                  bool
	files                                 []string
}

// maxParallel bounds --parallel: past this, more connections only add load.
const maxParallel = 32

// versionPattern is the API's: semantic, with no v before it and no build
// metadata after.
var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})` +
	`(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)

// publishFlags are the flags, set into o; date and notes are read by check.
func publishFlags(o *publishOptions, notesFile, date *string, public *bool) *flag.FlagSet {
	fs := flag.NewFlagSet("release publish", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors are printed once, by finish
	fs.StringVar(&o.product, "product", "", "the product's `ID` (prd_...)")
	fs.StringVar(&o.version, "version", "", "the release's `version`, such as 1.4.0 or 2.0.0-beta.1")
	fs.StringVar(&o.channel, "channel", "", "the `channel`, stable or beta (default for a new release: stable, or beta for a pre-release)")
	fs.StringVar(notesFile, "notes-file", "", "a plain text `file` of release notes, in UTF-8")
	fs.StringVar(date, "date", "", "the `date` compiled into the build, YYYY-MM-DD (default: the day the draft is made, in UTC)")
	fs.BoolVar(&o.draft, "draft", false, "upload, but leave the release as a draft")
	fs.BoolVar(&o.keepOthers, "keep-others", false, "with --draft: keep the draft's installers for platforms this run doesn't upload, to add to it from several jobs")
	fs.BoolVar(&o.existingDraft, "existing-draft", false, "publish the version's draft with the installers it has; takes no files")
	fs.BoolVar(public, "public", false, "let anyone download it from the product's public links, and plugins in trial; --public=false makes it private again (default for a new release: private)")
	fs.IntVar(&o.parallel, "parallel", 4, "how many `parts` to upload at once, 1 to 32")
	fs.StringVar(&o.sparkleKey, "sparkle-key", "", "a `file` holding the Sparkle EdDSA private key (generate_keys -x), to sign macOS installers for Sparkle")
	fs.BoolVar(&o.json, "json", false, "print the result as one line of JSON on stdout")
	return fs
}

// parseOptions reads and checks the flags. flag.ErrHelp asks for the help.
func parseOptions(args []string, getenv func(string) string) (publishOptions, error) {
	var o publishOptions
	var notesFile, date string
	var public bool
	fs := publishFlags(&o, &notesFile, &date, &public)
	if err := fs.Parse(args); err != nil {
		o.json = wantsJSON(args)
		if err == flag.ErrHelp { // Parse returns it bare
			return o, err
		}
		return o, flagError("release publish", err)
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "public" {
			o.public = &public
		}
	})
	o.files = fs.Args()
	fromTag := o.version == ""
	if fromTag {
		o.version = tagVersion(getenv)
	}
	for _, err := range []error{o.check(), o.checkVersion(fromTag), o.checkFiles()} {
		if err != nil {
			return o, err
		}
	}
	var err error
	if o.date, err = readDate(date); err != nil {
		return o, err
	}
	o.notes, err = readNotes(notesFile)
	return o, err
}

func (o publishOptions) checkVersion(fromTag bool) error {
	valid := len(o.version) <= 64 && versionPattern.MatchString(o.version)
	switch {
	case o.version == "":
		return usageErrorf("--version is required, except in a GitHub Actions run for a pushed tag")
	case !valid && fromTag:
		return usageErrorf("the tag %s isn't a version like v1.4.0; pass --version", o.version)
	case !valid:
		return usageErrorf("--version must be like 1.4.0 or 2.0.0-beta.2, without a v before it or a + after it")
	case o.channel == "stable" && strings.Contains(o.version, "-"):
		return usageErrorf("%s is a pre-release, which can only be on the beta channel", o.version)
	}
	return nil
}

func (o publishOptions) check() error {
	switch {
	case o.product == "":
		return usageErrorf("--product is required")
	case o.channel != "" && o.channel != "stable" && o.channel != "beta":
		return usageErrorf("--channel must be stable or beta")
	case o.parallel < 1 || o.parallel > maxParallel:
		return usageErrorf("--parallel must be 1 to %d", maxParallel)
	}
	return nil
}

func (o publishOptions) checkFiles() error {
	switch {
	case o.existingDraft && (o.draft || o.keepOthers):
		return usageErrorf("--existing-draft publishes the draft as it is, so it can't go with --draft or --keep-others")
	case o.existingDraft && len(o.files) > 0:
		return usageErrorf("--existing-draft takes no files")
	case o.keepOthers && !o.draft:
		return usageErrorf("--keep-others goes with --draft: publish once every job has uploaded, with --existing-draft")
	case !o.existingDraft && len(o.files) == 0:
		return usageErrorf("at least one installer is required")
	}
	for _, f := range o.files {
		if strings.HasPrefix(f, "--") {
			return usageErrorf("put the flags before the installers")
		}
	}
	return nil
}

func readDate(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil // nil is "not given"
	}
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return nil, usageErrorf("--date must be a date as YYYY-MM-DD")
	}
	return &d, nil
}

// maxNotes is the API's limit, in characters.
const maxNotes = 20_000

// readNotes reads the release notes. Text that isn't UTF-8 is refused: sent
// as it is, customers would read "\ufffd" for its accents.
func readNotes(path string) (*string, error) {
	if path == "" {
		return nil, nil // nil is "not given"
	}
	b, err := os.ReadFile(path) // G304: the file the user named
	if err != nil {
		return nil, usageErrorf("--notes-file: %w", err)
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) // Windows editors' byte order mark
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, usageErrorf("--notes-file: %s isn't UTF-8 text; save it as UTF-8", path)
	}
	notes := string(b)
	if utf8.RuneCountInString(strings.TrimSpace(notes)) > maxNotes {
		return nil, usageErrorf("--notes-file: release notes are at most 20,000 characters")
	}
	return &notes, nil
}

// fields are the release's channel, notes, date and public, as given.
func (o publishOptions) fields() map[string]any {
	body := map[string]any{}
	if o.public != nil {
		body["public"] = *o.public
	}
	if o.channel != "" {
		body["channel"] = o.channel
	}
	if o.notes != nil {
		body["notes"] = *o.notes
	}
	if o.date != nil {
		body["release_date"] = *o.date
	}
	return body
}

// tagVersion returns the pushed tag without its leading "v" when running in
// GitHub Actions for a tag, and "" otherwise.
func tagVersion(getenv func(string) string) string {
	if getenv("GITHUB_ACTIONS") != "true" || getenv("GITHUB_REF_TYPE") != "tag" {
		return ""
	}
	return strings.TrimPrefix(getenv("GITHUB_REF_NAME"), "v")
}

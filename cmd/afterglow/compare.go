package main

import (
	"fmt"
	"strings"
	"time"
)

// changed is the error for a draft that isn't as this run left it, or nil
// when d, the difference, is "".
func (p publisher) changed(d string) error {
	if d == "" {
		return nil
	}
	return conflictErrorf("another run changed %s while this one was working (%s), so this one stopped; "+
		"don't publish one version from two jobs at once, unless each uses --draft --keep-others", p.opts.version, d)
}

// differs is difference, and then settles: all this run was given.
func (p publisher) differs(r releaseJSON, files []installer) string {
	if d := p.difference(r, files); d != "" {
		return d
	}
	return p.opts.settles(&r)
}

// missing says which of files the draft r lost, or "". They may still be
// checked, and others may be beside them.
func (p publisher) missing(r releaseJSON, files []installer) string {
	for _, in := range files {
		if a := find(r, in); !reusable(a, in) || !sentAlready(a) {
			return "it no longer has " + in.name
		}
	}
	return ""
}

// sentAlready reports whether a's bytes are there, checked or not.
func sentAlready(a *artifactJSON) bool { return a.State == "uploaded" || a.State == "verifying" }

// difference says how r's installers differ from files, or "" when it holds
// exactly them, all checked. With --keep-others r may hold more, and with
// --existing-draft it is taken as it is.
func (p publisher) difference(r releaseJSON, files []installer) string {
	if p.opts.existingDraft {
		return ""
	}
	for _, in := range files {
		a := find(r, in)
		switch {
		case a == nil:
			return fmt.Sprintf("it has no installer for %s/%s", in.platform, in.arch)
		case a.FileName != in.name:
			return fmt.Sprintf("its %s/%s installer is %s, not %s", in.platform, in.arch, a.FileName, in.name)
		case a.SHA256 != in.sha256 || a.Size != in.size:
			return in.name + " is another build"
		case a.Sparkle != in.sparkle:
			return in.name + " has another Sparkle signature, or none"
		case a.State != "uploaded":
			return in.name + " is not uploaded"
		}
	}
	for i := range r.Artifacts {
		if a := &r.Artifacts[i]; !p.opts.keepOthers && target(a, files) == nil {
			return "it also has " + a.FileName
		}
	}
	return ""
}

// reusable reports whether a, the draft's installer for in's target, is
// in's file and may be kept or resumed: not one whose check failed. Any
// change to the Sparkle signature uploads the installer again.
func reusable(a *artifactJSON, in installer) bool {
	return a != nil && a.SHA256 == in.sha256 && a.Size == in.size && a.Sparkle == in.sparkle &&
		a.FileName == in.name && a.State != "failed"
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

// settles says which of the channel, notes, date and public given r doesn't
// have, or "": what another run set while this one was working.
func (o publishOptions) settles(r *releaseJSON) string {
	if d := o.changes(*r); d != "" {
		return d
	}
	if o.public != nil && *o.public != r.Public {
		return "it is " + visibility(r)
	}
	return ""
}

func visibility(r *releaseJSON) string {
	if r.Public {
		return "public"
	}
	return "private"
}

// changes says which of the channel, notes and date given differ from the
// published r's, or "".
func (o publishOptions) changes(r releaseJSON) string {
	switch {
	case o.channel != "" && o.channel != r.Channel:
		return "its channel is " + r.Channel
	case o.notes != nil && strings.TrimSpace(*o.notes) != r.Notes:
		return "its notes are different"
	case o.date != nil && o.date.Format(time.DateOnly) != r.ReleaseDate.UTC().Format(time.DateOnly):
		return "its date is " + r.ReleaseDate.UTC().Format(time.DateOnly)
	}
	return ""
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

// result is what --json prints: one object on one line of stdout. Fields
// are added, never renamed or removed (ADR 0144).
type result struct {
	OK bool `json:"ok"`
	// A release publish that got as far as the release.
	ReleaseID  string            `json:"release_id,omitempty"`
	ProductID  string            `json:"product_id,omitempty"`
	Version    string            `json:"version,omitempty"`
	State      string            `json:"state,omitempty"`
	Channel    string            `json:"channel,omitempty"`
	Mode       string            `json:"mode,omitempty"`
	Public     *bool             `json:"public,omitempty"`
	Installers []resultInstaller `json:"installers,omitzero"` // [] when it has none
	// A content seal.
	File         string       `json:"file,omitempty"`
	ContentKeyID string       `json:"content_key_id,omitempty"`
	Error        *resultError `json:"error,omitempty"`
}

type resultInstaller struct {
	ID       string `json:"id"`
	FileName string `json:"file_name"`
	Platform string `json:"platform"`
	Arch     string `json:"arch"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	State    string `json:"state"`
}

type resultError struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	ExitCode int    `json:"exit_code"`
}

func releaseResult(r *releaseJSON, mode string) result {
	if r.ID == "" {
		return result{Mode: mode}
	}
	out := result{
		ReleaseID: r.ID, ProductID: r.ProductID, Version: r.Version, State: r.State, Channel: r.Channel,
		Mode: mode, Public: &r.Public, Installers: []resultInstaller{},
	}
	for i := range r.Artifacts {
		a := &r.Artifacts[i]
		out.Installers = append(out.Installers, resultInstaller{a.ID, a.FileName, a.Platform, a.Arch, a.Size, a.SHA256, a.State})
	}
	return out
}

// finish ends a command: the error to stderr, or the closing line to
// stdout; with --json, the result to stdout instead. It returns the exit
// code.
func finish(ctx context.Context, asJSON bool, stdout, stderr io.Writer, res result, said string, err error) int {
	exit, name := outcome(ctx, err)
	if exit == exitInterrupted {
		err = errors.New("interrupted; run the same command again to continue")
	}
	if err != nil {
		printError(stderr, err)
		res.Error = &resultError{Code: name, Message: oneLine(err.Error()), ExitCode: exit}
	}
	res.OK = err == nil
	switch {
	case asJSON:
		b, _ := json.Marshal(res) // strings, numbers and booleans only
		_, _ = fmt.Fprintln(stdout, string(b))
	case err == nil:
		_, _ = fmt.Fprintln(stdout, said)
	}
	return exit
}

// wantsJSON finds --json among args the flag package may have stopped
// reading at an error before it.
func wantsJSON(args []string) bool {
	for _, a := range args {
		switch a {
		case "--json", "-json", "--json=true", "-json=true":
			return true
		case "--":
			return false
		}
	}
	return false
}

// printHelp writes a command's usage and its flags, with the two dashes the
// documentation uses.
func printHelp(w io.Writer, usage string, fs *flag.FlagSet) {
	_, _ = fmt.Fprintln(w, usage)
	fs.VisitAll(func(f *flag.Flag) {
		kind, text := flag.UnquoteUsage(f)
		_, _ = fmt.Fprintf(w, "  --%s\n        %s\n", strings.TrimSpace(f.Name+" "+kind), text)
	})
}

// flagError turns the flag package's error into ours, with two dashes and
// where to read more.
func flagError(command string, err error) error {
	return usageErrorf("%s (run \"afterglow %s -h\" for the flags)", strings.Replace(err.Error(), ": -", ": --", 1), command)
}

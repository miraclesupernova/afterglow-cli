package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Exit codes: part of what the CLI promises, so a script can tell a key it
// must replace from a failure it should run again (ADR 0144).
const (
	exitOK          = 0
	exitFailed      = 1   // anything not below, such as an installer that failed its check
	exitUsage       = 2   // the command, a file or a value is wrong: fix it first
	exitKey         = 3   // the API key was refused, or lacks the permission
	exitConflict    = 4   // the release, or the account's storage, doesn't allow it
	exitTemporary   = 5   // the network, the API or storage: run the same command again
	exitInterrupted = 130 // Ctrl-C or SIGTERM
)

// exitError is an error that knows its exit code and its name in --json.
type exitError struct {
	exit int
	name string
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func usageErrorf(format string, a ...any) error {
	return &exitError{exitUsage, "INVALID_INPUT", fmt.Errorf(format, a...)}
}

func conflictErrorf(format string, a ...any) error {
	return &exitError{exitConflict, "RELEASE_CONFLICT", fmt.Errorf(format, a...)}
}

func temporaryErrorf(format string, a ...any) error {
	return &exitError{exitTemporary, "TEMPORARY", fmt.Errorf(format, a...)}
}

// outcome is err's exit code, and its name in --json: the API's own code
// when the API gave one.
func outcome(ctx context.Context, err error) (exit int, name string) {
	if err == nil {
		return exitOK, ""
	}
	if ctx.Err() != nil {
		return exitInterrupted, "INTERRUPTED"
	}
	if e, ok := errors.AsType[*exitError](err); ok {
		return e.exit, e.name
	}
	e, ok := errors.AsType[*apiError](err)
	if !ok {
		return exitFailed, "FAILED"
	}
	name = e.Code
	if name == "" {
		name = fmt.Sprintf("HTTP_%d", e.Status)
	}
	if retryable(e) {
		return exitTemporary, name
	}
	if e.Code == "RELEASE_NOT_FOUND" || e.Code == "ARTIFACT_NOT_FOUND" {
		return exitConflict, name // this run had found it: another took it away
	}
	if exit, ok := exitByStatus[e.Status]; ok {
		return exit, name
	}
	return exitFailed, name
}

// exitByStatus is the exit code of an API refusal that no retry mends.
var exitByStatus = map[int]int{
	http.StatusBadRequest:          exitUsage,
	http.StatusNotFound:            exitUsage,
	http.StatusUnprocessableEntity: exitUsage,
	http.StatusUnauthorized:        exitKey,
	http.StatusForbidden:           exitKey,
	http.StatusConflict:            exitConflict,
}

// oneLine keeps an error on one line: a file name or a server's message with
// a newline in it could otherwise start a line that GitHub's runner reads as
// a command ("::error::...").
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

func printError(w io.Writer, err error) {
	_, _ = fmt.Fprintln(w, "afterglow:", oneLine(err.Error()))
}

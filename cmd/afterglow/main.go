// Command afterglow uploads a plugin's installers to Afterglow and publishes
// the release, using only the public /v1 API. It also seals content that
// only a licence unlocks, with no network at all.
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// cliVersion is the version this binary reports: the one set at build time,
// or, for `go install ...@v0.1.0`, the module version Go recorded.
func cliVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return version
}

const usage = `usage: afterglow <command>

commands:
  release publish   upload installers and publish a release
  content seal      encrypt a file that only a licence unlocks
  version           print the CLI version

Run "afterglow release publish -h" or "afterglow content seal -h" for the flags.`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		args = []string{"help"}
	}
	switch args[0] {
	case "help", "-h", "--help":
		_, _ = fmt.Fprintln(stdout, usage)
		return 0
	case "release":
		// The first Ctrl-C stops the upload, and running the same command
		// again resumes it. Once the context is canceled the handler is
		// removed, so a second Ctrl-C ends the process at once.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		go func() {
			<-ctx.Done()
			stop()
		}()
		return runRelease(ctx, args[1:], os.Getenv, httpClient(), stdout, stderr) // the CLI reads its own environment
	case "content":
		return runContent(args[1:], os.Getenv, stdout, stderr) // the CLI reads its own environment
	case "version", "--version":
		_, _ = fmt.Fprintln(stdout, "afterglow", cliVersion())
		return 0
	default:
		printError(stderr, fmt.Errorf("unknown command %q; run \"afterglow help\" for the commands", args[0]))
		return exitUsage
	}
}

// httpClient sets timeouts for connecting, the TLS handshake and the first
// byte of a response. A large part on a slow connection can take a long
// time, so there is no overall timeout. Redirects are not followed: neither
// the API nor storage redirects, and following one could carry the API key
// to another host or downgrade the connection.
func httpClient() *http.Client {
	return &http.Client{CheckRedirect: noRedirects, Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   8,
	}}
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

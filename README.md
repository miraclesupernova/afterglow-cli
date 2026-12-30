# afterglow

The command-line tool for [Afterglow](https://afterglow.audio). It uploads your plugin's installers
and publishes the release, from your machine or from CI.

```sh
export AFTERGLOW_API_KEY=agsk_live_...
afterglow release publish \
  --product prd_01jdq8m5x3t0b6s8m4w2c9v7ra \
  --version 1.4.0 \
  --notes-file CHANGES.txt \
  "dist/Meridian 1.4.0.pkg" "dist/Meridian 1.4.0.exe"
```

If it is interrupted, run the same command again: installers already uploaded are kept, and one that
was only partly uploaded is sent again. Before publishing, it waits while Afterglow checks each uploaded installer's SHA-256; if a check fails,
running the command again uploads that installer anew.
`afterglow release publish -h` lists every flag, and the
[releases guide](https://docs.afterglow.audio/docs/releases) explains them.

It also encrypts content that only a valid licence unlocks:

```sh
export AFTERGLOW_CONTENT_KEY=agck_...
afterglow content seal --out presets.sealed presets.bin
```

The [licence-bound content guide](https://docs.afterglow.audio/docs/licence-bound-content) shows how
the plugin opens it. This command uses no network.

## Install

With [Homebrew](https://brew.sh), on macOS or Linux:

```sh
brew install miraclesupernova/tap/afterglow
```

Or download the archive for your platform from
[Releases](https://github.com/miraclesupernova/afterglow-cli/releases), check it against
`SHA256SUMS`, and put `afterglow` on your PATH:

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing
tar -xzf afterglow_<version>_darwin_arm64.tar.gz
```

On Linux, check with `sha256sum -c SHA256SUMS --ignore-missing`. From 1.0.0, `gh attestation verify
<archive> --repo miraclesupernova/afterglow-cli` also proves that this repository's release workflow
built it. On Windows, unzip
`afterglow_<version>_windows_amd64.zip` (or `_arm64`). From 0.3.1, the Windows programs are signed by
Miracle Supernova OÜ: see **Properties > Digital Signatures** in Explorer. On macOS, if you downloaded the archive in a
browser, run `xattr -d com.apple.quarantine afterglow` once so Gatekeeper lets it run.

With Go 1.26 or later, you can also build it yourself:

```sh
go install github.com/miraclesupernova/afterglow-cli/cmd/afterglow@latest
```

From a GitHub workflow, use the [Afterglow release Action](https://github.com/miraclesupernova/afterglow-action),
which installs and checks the CLI for you.

## Configuration

| Variable | |
|---|---|
| `AFTERGLOW_API_KEY` | Required for `release publish`. A secret key, or a restricted key with `releases:read` and `releases:write`. |
| `AFTERGLOW_API_URL` | The API to use. Defaults to `https://api.afterglow.audio`. |
| `AFTERGLOW_SPARKLE_KEY` | Your Sparkle private key (base64), to sign macOS installers for Sparkle updates. `--sparkle-key` takes the same key from a file instead. |
| `AFTERGLOW_CONTENT_KEY` | Your product's content key (`agck_...`), for `afterglow content seal`. `--key-file` takes the same key from a file instead. |

In a GitHub Actions run for a pushed tag, `--version` defaults to the tag without its leading `v`.

## In a script

`--json` prints the result as one line of JSON on stdout; progress and errors go to stderr. The exit
code is 0 when it's done, 1 for a failure such as an installer's check, 2 for a wrong command, file or
value, 3 for a refused key, 4 when the release or your storage quota doesn't allow it, 5 for a
temporary failure (run the same command again) and 130 when interrupted. From 1.0.0 these, and the
flags, only change by adding.

## Support

We don't accept pull requests here. Please report bugs and ask questions at
<support@afterglow.audio>.

## Licence

Apache License 2.0. See [LICENSE](LICENSE), and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for
the Go packages it contains.

package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// maxSparkleFile is the largest installer the CLI signs for Sparkle. Ed25519 signs the
// whole file in memory, as Sparkle's own sign_update does.
const maxSparkleFile = 4 << 30

var errSparkleKey = errors.New("the Sparkle key must be the base64 private key that Sparkle 2's generate_keys -x exports (32 bytes); " +
	"keys from Sparkle 1 aren't supported, so generate a new pair with Sparkle 2")

// sparkleKey reads a Sparkle EdDSA private key from the file at path, or
// from AFTERGLOW_SPARKLE_KEY when path is empty. Sparkle 1 stored a 96-byte
// expanded key that the seed can't be recovered from, so that format is
// rejected with an explanation.
func sparkleKey(path string, getenv func(string) string) (ed25519.PrivateKey, error) {
	raw := getenv("AFTERGLOW_SPARKLE_KEY")
	if path != "" {
		b, err := os.ReadFile(path) // G304: the key file the user named
		if err != nil {
			// Not the path itself: a key pasted here by mistake would be
			// printed, and CI logs keep it.
			return nil, errors.New("--sparkle-key: can't read the key file; the flag takes a file path, " +
				"and AFTERGLOW_SPARKLE_KEY takes the key itself")
		}
		raw = string(b)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, errSparkleKey
	}
	if len(b) != ed25519.SeedSize {
		return nil, errSparkleKey
	}
	return ed25519.NewKeyFromSeed(b), nil
}

// signForSparkle returns the installer's EdDSA signature in base64, made
// over the file's bytes as Sparkle's sign_update does.
func signForSparkle(ctx context.Context, key ed25519.PrivateKey, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() > maxSparkleFile {
		return "", fmt.Errorf("%s: over 4 GiB, too large to sign for Sparkle", path)
	}
	b, err := os.ReadFile(path) // G304: the installer the user asked to upload
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, b)), nil
}

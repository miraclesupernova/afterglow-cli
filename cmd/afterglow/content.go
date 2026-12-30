package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
)

// A sealed content file, which the SDK's openContent reads: contentMagic,
// the key's ID (8 bytes), a random nonce (24) and the content under
// XChaCha20-Poly1305, whose tag ends the file. The magic and the ID are
// authenticated with it.
const (
	contentMagic   = "AFGLCT01"
	contentIDSize  = 8
	contentKeyText = "agck_"
	// maxContentFile keeps a file the plugin opens in memory, whole, to a
	// size it can: seal larger content as several files.
	maxContentFile = 256 << 20
)

const contentUsage = `usage: afterglow content seal --out <file> <file>

Encrypts a file with your product's content key, so that only a plugin with
a valid licence can open it. The key comes from AFTERGLOW_CONTENT_KEY, or
from a file named by --key-file. Copy it from the product's page in the
console; test and live mode have different keys.

flags:`

// contentKey is a product's content key.
type contentKey struct {
	id  [contentIDSize]byte
	key []byte
}

// name is the key's ID as the console shows it.
func (k contentKey) name() string { return "cnk_" + hex.EncodeToString(k.id[:]) }

var errContentKey = usageErrorf("the content key must be the whole text the console shows, starting with agck_; copy it again")

// parseContentKey reads the key as the console shows it. Its last four
// bytes check the rest: a mistyped key would seal content nobody can open.
func parseContentKey(text string) (contentKey, error) {
	enc := base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
	body, ok := strings.CutPrefix(strings.TrimSpace(text), contentKeyText)
	raw, err := enc.DecodeString(body)
	if !ok || err != nil || len(raw) != chacha20poly1305.KeySize+4 || enc.EncodeToString(raw) != body {
		return contentKey{}, errContentKey
	}
	k := contentKey{key: raw[:chacha20poly1305.KeySize]}
	d := sha256.Sum256(append([]byte("afterglow-content-key-v1\n"), k.key...))
	if !bytes.Equal(d[contentIDSize:contentIDSize+4], raw[chacha20poly1305.KeySize:]) {
		return contentKey{}, errContentKey
	}
	copy(k.id[:], d[:])
	return k, nil
}

// readContentKey takes the key from the file at path, or from the
// environment when path is empty.
func readContentKey(path string, getenv func(string) string) (contentKey, error) {
	text := getenv("AFTERGLOW_CONTENT_KEY")
	if path != "" {
		b, err := os.ReadFile(path) // G304: the key file the user named
		if err != nil {
			// Not the path itself: a key pasted here by mistake would be
			// printed, and CI logs keep it.
			return contentKey{}, usageErrorf("--key-file: can't read the key file; the flag takes a file path, " +
				"and AFTERGLOW_CONTENT_KEY takes the key itself")
		}
		text = string(b)
	}
	if strings.TrimSpace(text) == "" {
		return contentKey{}, usageErrorf("set AFTERGLOW_CONTENT_KEY to your product's content key, or pass --key-file")
	}
	return parseContentKey(text)
}

// sealContent encrypts plain under k, with a nonce read from random.
func sealContent(k contentKey, plain []byte, random io.Reader) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(k.key)
	if err != nil {
		return nil, err
	}
	head := append([]byte(contentMagic), k.id[:]...)
	out := make([]byte, len(head)+aead.NonceSize(), len(head)+aead.NonceSize()+len(plain)+aead.Overhead())
	copy(out, head)
	nonce := out[len(head):]
	if _, err := io.ReadFull(random, nonce); err != nil {
		return nil, fmt.Errorf("no randomness: %w", err)
	}
	return aead.Seal(out, nonce, plain, head), nil
}

func runContent(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("content seal", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors are printed once, by finish
	out := fs.String("out", "", "the sealed `file` to write")
	keyFile := fs.String("key-file", "", "a `file` holding the content key, instead of AFTERGLOW_CONTENT_KEY")
	asJSON := fs.Bool("json", false, "print the result as one line of JSON on stdout")
	if len(args) > 0 && isHelp(args[0]) {
		args = []string{"seal", "-h"}
	}
	if len(args) == 0 || args[0] != "seal" {
		printError(stderr, errors.New(`the command is "afterglow content seal" (add -h for its flags)`))
		return exitUsage
	}
	err := fs.Parse(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		printHelp(stdout, contentUsage, fs)
		return exitOK
	}
	if err != nil {
		*asJSON = wantsJSON(args)
		err = flagError("content seal", err)
	} else {
		err = checkSeal(*out, fs.Args())
	}
	var k contentKey
	if err == nil {
		k, err = readContentKey(*keyFile, getenv)
	}
	if err == nil {
		err = sealFile(k, fs.Arg(0), *out)
	}
	var res result
	if err == nil {
		res = result{File: *out, ContentKeyID: k.name()}
	}
	return finish(context.Background(), *asJSON, stdout, stderr, res, fmt.Sprintf("sealed %s with %s", *out, k.name()), err)
}

// checkSeal checks that one file and --out are named.
func checkSeal(out string, files []string) error {
	switch {
	case len(files) > 1 && strings.HasPrefix(files[1], "-"):
		return usageErrorf("put the flags before the file")
	case len(files) != 1:
		return usageErrorf("name one file to seal")
	case out == "":
		return usageErrorf("--out is required: the sealed file to write")
	}
	return nil
}

func isHelp(arg string) bool {
	return arg == "help" || arg == "-h" || arg == "-help" || arg == "--help"
}

// sealFile writes in, sealed, to out: whole or not at all, so a build that
// stops halfway never packages a cut-off file.
func sealFile(k contentKey, in, out string) error {
	info, err := os.Stat(in)
	if errors.Is(err, os.ErrNotExist) {
		// Not the name itself: it may be a key pasted here by mistake.
		return usageErrorf("the file to seal doesn't exist")
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return usageErrorf("%s is not a file", in)
	}
	if info.Size() > maxContentFile {
		return usageErrorf("%s: over 256 MiB; the plugin opens a sealed file in memory, so seal it as several smaller ones", in)
	}
	if to, err := os.Stat(out); err == nil && os.SameFile(info, to) {
		return usageErrorf("--out is the file to seal: name another, so the original stays")
	}
	plain, err := os.ReadFile(in) // G304: the file the user asked to seal
	if err != nil {
		return err
	}
	sealed, err := sealContent(k, plain, rand.Reader)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(out), ".afterglow-seal-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone already once renamed
	_, writeErr := tmp.Write(sealed)
	if err := errors.Join(writeErr, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), out)
}

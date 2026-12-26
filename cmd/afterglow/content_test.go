package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
)

// keyText is the content key made of fill, as the console shows it.
func keyText(fill byte) string {
	key := bytes.Repeat([]byte{fill}, 32)
	d := sha256.Sum256(append([]byte("afterglow-content-key-v1\n"), key...))
	return "agck_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(append(key, d[8:12]...)))
}

func openContent(t *testing.T, fill byte, sealed []byte) []byte {
	t.Helper()
	aead, err := chacha20poly1305.NewX(bytes.Repeat([]byte{fill}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) < 40 || string(sealed[:8]) != "AFGLCT01" {
		t.Fatalf("not a sealed file: %x", sealed)
	}
	plain, err := aead.Open(nil, sealed[16:40], sealed[40:], sealed[:16])
	if err != nil {
		t.Fatalf("does not open: %v", err)
	}
	return plain
}

func seal(env string, args ...string) (int, string) {
	var out bytes.Buffer
	code := runContent(append([]string{"seal"}, args...), func(name string) string {
		if name == "AFTERGLOW_CONTENT_KEY" {
			return env
		}
		return ""
	}, &out, &out)
	return code, out.String()
}

// The key comes from the environment or a file; the file written opens with
// it, and the output names the key by its ID, never the key.
func TestSealsAFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in, keyFile := filepath.Join(dir, "presets.bin"), filepath.Join(dir, "key")
	body := bytes.Repeat([]byte("preset"), 1000)
	if os.WriteFile(in, body, 0o600) != nil || os.WriteFile(keyFile, []byte(keyText(2)+"\n"), 0o600) != nil {
		t.Fatal("setup")
	}
	var seen [][]byte
	for name, c := range map[string]struct {
		fill byte
		env  string
		args []string
	}{
		"environment": {1, keyText(1), nil},
		"again":       {1, keyText(1), nil},
		"file":        {2, keyText(1), []string{"--key-file", keyFile}}, // the flag wins
	} {
		out := filepath.Join(dir, name+".sealed")
		code, text := seal(c.env, append(c.args, "--out", out, in)...)
		if code != 0 || !strings.Contains(text, "with cnk_") || strings.Contains(text, "agck_") {
			t.Fatalf("%s: %d %s", name, code, text)
		}
		sealed, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(openContent(t, c.fill, sealed), body) {
			t.Errorf("%s: another content", name)
		}
		seen = append(seen, sealed[16:40])
	}
	if bytes.Equal(seen[0], seen[1]) || bytes.Equal(seen[1], seen[2]) {
		t.Error("two files share a nonce")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".afterglow-seal-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// A key with one wrong character is refused before anything is written, and
// no error repeats what was given as the key.
func TestRefusesWhatWouldSealUnusableContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	if err := os.WriteFile(in, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big")
	if err := errors.Join(os.WriteFile(big, nil, 0o600), os.Truncate(big, 256<<20+1)); err != nil { // sparse: no disk
		t.Fatal(err)
	}
	good := keyText(1)
	typo := []byte(good)
	typo[20] = 'z'
	last := good[:len(good)-1] + "b" // the same bytes but for spare bits, or another check
	for name, c := range map[string]struct {
		env  string
		args []string
	}{
		"no key":            {"", []string{"--out", out, in}},
		"a mistyped key":    {string(typo), []string{"--out", out, in}},
		"a changed end":     {last, []string{"--out", out, in}},
		"a cut key":         {good[:40], []string{"--out", out, in}},
		"no prefix":         {strings.TrimPrefix(good, "agck_"), []string{"--out", out, in}},
		"upper case":        {strings.ToUpper(good), []string{"--out", out, in}},
		"a key as the path": {"", []string{"--key-file", good, "--out", out, in}},
		"a missing input":   {good, []string{"--out", out, filepath.Join(dir, "none")}},
		"over 256 MiB":      {good, []string{"--out", out, big}},
		"no --out":          {good, []string{in}},
		"two inputs":        {good, []string{"--out", out, in, in}},
	} {
		code, text := seal(c.env, c.args...)
		if code == 0 {
			t.Errorf("%s: accepted", name)
		}
		if strings.Contains(text, good[10:30]) {
			t.Errorf("%s: the output repeats the key: %s", name, text)
		}
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("%s: wrote a file", name)
		}
	}
	if code, text := seal(good, "--out", in, in); code == 0 {
		t.Errorf("sealed a file over itself: %s", text)
	}
	if b, _ := os.ReadFile(in); string(b) != "x" {
		t.Error("the original changed")
	}
	if code, _ := seal(good, "--help"); code != 0 {
		t.Error("--help fails")
	}
}

func TestSealNeedsRandomness(t *testing.T) {
	t.Parallel()
	k, err := parseContentKey(keyText(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sealContent(k, []byte("x"), strings.NewReader("short")); err == nil {
		t.Error("sealed without a whole nonce")
	}
	empty, err := sealContent(k, nil, rand.Reader)
	if err != nil || len(openContent(t, 1, empty)) != 0 {
		t.Errorf("empty content: %v", err)
	}
}

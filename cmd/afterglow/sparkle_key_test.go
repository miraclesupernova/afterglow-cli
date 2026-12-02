package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

// TestSparkleKey checks the key format Sparkle's generate_keys -x exports and
// rejects the others.
func TestSparkleKey(t *testing.T) {
	t.Parallel()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	want := ed25519.NewKeyFromSeed(seed)
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(base64.StdEncoding.EncodeToString(b)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	none := func(string) string { return "" }
	if k, err := sparkleKey(write("seed", seed), none); err != nil || !k.Equal(want) {
		t.Errorf("the seed: %v", err)
	}
	env := func(k string) string {
		return map[string]string{"AFTERGLOW_SPARKLE_KEY": base64.StdEncoding.EncodeToString(seed)}[k]
	}
	if k, err := sparkleKey("", env); err != nil || !k.Equal(want) {
		t.Errorf("from the environment: %v", err)
	}
	if k, err := sparkleKey("", none); err != nil || k != nil {
		t.Errorf("none: %v %v", k, err)
	}
	for name, path := range map[string]string{
		"not base64":               filepath.Join(dir, "bad"),
		"too short":                write("short", make([]byte, 16)),
		"Sparkle 1's 96-byte form": write("old", make([]byte, 96)),
		"a 64-byte Go private key": write("go", want),
	} {
		_ = os.WriteFile(filepath.Join(dir, "bad"), []byte("not base64!"), 0o600)
		if _, err := sparkleKey(path, none); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := sparkleKey(filepath.Join(dir, "missing"), none); err == nil {
		t.Error("a missing file: accepted")
	}
}

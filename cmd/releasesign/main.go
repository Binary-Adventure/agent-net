package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"flag"
	"fmt"
	"os"
	"strings"
)

func main() {
	key := flag.String("key", os.Getenv("RELEASE_SIGNING_KEY"), "base64 std 32-byte Ed25519 seed (default env RELEASE_SIGNING_KEY)")
	in := flag.String("in", "SHA256SUMS", "input file to sign")
	out := flag.String("out", "SHA256SUMS.sig", "output signature file")
	flag.Parse()
	if err := run(*key, *in, *out); err != nil {
		fmt.Fprintln(os.Stderr, "releasesign:", err)
		os.Exit(1)
	}
}

func run(key, in, out string) error {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	if err != nil {
		return fmt.Errorf("decode key: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return fmt.Errorf("key must be a %d-byte Ed25519 seed, got %d bytes", ed25519.SeedSize, len(seed))
	}
	data, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), data)
	return os.WriteFile(out, []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644)
}

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSign(t *testing.T) {
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	keyFile := filepath.Join(dir, "key")
	if err := os.WriteFile(keyFile, []byte(base64.StdEncoding.EncodeToString(priv.Seed())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := loadKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "rpatch-agent-linux-amd64")
	if err := os.WriteFile(bin, []byte("ELF binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sign(key, bin, manifest{Version: "abc", OS: "linux", Arch: "amd64", Built: 42}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(bin + ".manifest")
	sig, _ := os.ReadFile(bin + ".manifest.sig")
	raw, _ := base64.StdEncoding.DecodeString(string(sig))
	if !ed25519.Verify(priv.Public().(ed25519.PublicKey), body, raw) {
		t.Fatal("signature does not verify")
	}
	var m manifest
	sum := sha256.Sum256([]byte("ELF binary"))
	if json.Unmarshal(body, &m) != nil || m.SHA256 != hex.EncodeToString(sum[:]) || m.Size != 10 || m.Built != 42 {
		t.Fatalf("manifest: %+v", m)
	}
	if err := os.WriteFile(keyFile, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadKey(keyFile); err == nil {
		t.Fatal("bad key accepted")
	}
}

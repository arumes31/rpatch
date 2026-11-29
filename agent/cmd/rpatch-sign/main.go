// Command rpatch-sign writes the signed release manifest of an agent binary:
// <binary>.manifest (JSON) and <binary>.manifest.sig (base64 Ed25519). The
// agents verify both with the public key compiled into them before they
// replace themselves (see verifyManifest in cmd/rpatch-agent).
//
//	rpatch-sign -key /run/secrets/agent_signing_key -version <commit> -built <unix> -os linux -arch amd64 rpatch-agent-linux-amd64
//
// The key file holds a base64 Ed25519 seed (32 bytes) or private key (64 bytes).
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
)

type manifest struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Built   int64  `json:"built"`
}

func loadKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied key path.
	if err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, errors.New("key is not base64")
	}
	switch len(b) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(b), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(b), nil
	}
	return nil, errors.New("key must be a 32-byte seed or 64-byte private key")
}

func sign(key ed25519.PrivateKey, bin string, m manifest) error {
	data, err := os.ReadFile(bin) // #nosec G304 -- the binary to sign.
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	m.SHA256, m.Size = hex.EncodeToString(sum[:]), int64(len(data))
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(bin+".manifest", body, 0o644); err != nil { // #nosec G306 -- public release data.
		return err
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(key, body))
	return os.WriteFile(bin+".manifest.sig", []byte(sig), 0o644) // #nosec G306 -- public release data.
}

func main() {
	keyPath := flag.String("key", "", "file with the base64 Ed25519 signing key")
	version := flag.String("version", "", "release version (commit)")
	built := flag.Int64("built", 0, "build time, Unix seconds (as compiled into the agent)")
	goos := flag.String("os", "linux", "target OS")
	arch := flag.String("arch", "", "target architecture")
	pub := flag.Bool("pub", false, "print the public key of -key and exit")
	flag.Parse()
	key, err := loadKey(*keyPath)
	if err != nil {
		log.Fatalf("signing key: %v", err)
	}
	if *pub {
		fmt.Println(base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return
	}
	if flag.NArg() != 1 || *version == "" || *built <= 0 || *arch == "" {
		log.Fatal("usage: rpatch-sign -key K -version V -built N -os linux -arch A <binary>")
	}
	if err := sign(key, flag.Arg(0), manifest{Version: *version, OS: *goos, Arch: *arch, Built: *built}); err != nil {
		log.Fatal(err)
	}
}

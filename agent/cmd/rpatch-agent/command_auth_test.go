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
	"runtime"
	"strings"
	"testing"
	"time"
)

func signTestCommand(t *testing.T, priv ed25519.PrivateKey, cmd CommandPayload) CommandPayload {
	t.Helper()
	msg, err := commandMessage(cmd)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg))
	return cmd
}

func TestVerifyCommand(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old, oldFile := CommandPubKey, seenCommandsFile
	t.Cleanup(func() { CommandPubKey, seenCommandsFile = old, oldFile })
	seenCommandsFile = filepath.Join(t.TempDir(), "seen-commands.json")

	now := time.Now()
	base := CommandPayload{ID: "job", Action: "apply_updates", Packages: []string{"curl"}, NodeID: "node-1", ExpiresAt: now.Add(time.Minute).Unix()}

	CommandPubKey = ""
	if err := verifyCommand(CommandPayload{Action: "check_updates"}, "node-1", now); err != nil {
		t.Fatalf("unsigned command rejected without a configured key: %v", err)
	}

	CommandPubKey = base64.StdEncoding.EncodeToString(pub)
	valid := signTestCommand(t, priv, base)
	if err := verifyCommand(valid, "node-1", now); err != nil {
		t.Fatalf("valid command rejected: %v", err)
	}
	if err := verifyCommand(valid, "node-1", now); err == nil {
		t.Fatal("replayed command accepted")
	}
	// An agent restart forgets the in-memory cache but reloads the file.
	seenCommandsMu.Lock()
	seenCommands, seenCommandsLoaded = map[string]time.Time{}, false
	seenCommandsMu.Unlock()
	if err := verifyCommand(valid, "node-1", now); err == nil {
		t.Fatal("command replayed after restart accepted")
	}

	// A 64-byte signature encodes to 86 Base64 characters plus "==": the last
	// character carries 4 unused bits. Setting them yields different text
	// that lenient decoding maps to the same signature bytes.
	fresh := signTestCommand(t, priv, CommandPayload{ID: "job-2", Action: "check_updates", NodeID: "node-1", ExpiresAt: now.Add(time.Minute).Unix()})
	if err := verifyCommand(fresh, "node-1", now); err != nil {
		t.Fatalf("valid command rejected: %v", err)
	}
	alt := fresh
	last := strings.IndexByte(alt.Signature, '=') - 1
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	alt.Signature = alt.Signature[:last] + string(alphabet[strings.IndexByte(alphabet, alt.Signature[last])|1]) + alt.Signature[last+1:]
	if alt.Signature == fresh.Signature {
		t.Fatal("test did not produce an alternative encoding")
	}
	if decoded, err := base64.StdEncoding.DecodeString(alt.Signature); err != nil || string(decoded) != string(mustDecode(t, fresh.Signature)) {
		t.Fatalf("alternative encoding does not decode to the same signature: %v", err)
	}
	if err := verifyCommand(alt, "node-1", now); err == nil {
		t.Fatal("replay with an alternative signature encoding accepted")
	}

	tampered := signTestCommand(t, priv, base)
	tampered.Packages = []string{"tampered"}
	expiredCmd := base
	expiredCmd.ExpiresAt = now.Add(-time.Second).Unix()
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	for name, tc := range map[string]struct {
		cmd    CommandPayload
		nodeID string
	}{
		"unsigned":    {base, "node-1"},
		"tampered":    {tampered, "node-1"},
		"other node":  {signTestCommand(t, priv, base), "node-2"},
		"expired":     {signTestCommand(t, priv, expiredCmd), "node-1"},
		"foreign key": {signTestCommand(t, otherPriv, base), "node-1"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := verifyCommand(tc.cmd, tc.nodeID, now); err == nil {
				t.Fatal("command accepted")
			}
		})
	}
	// Corrupt seen-commands.json must fail closed rather than silently resetting replay state.
	if err := os.WriteFile(seenCommandsFile, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	seenCommandsMu.Lock()
	seenCommands, seenCommandsLoaded = map[string]time.Time{}, false
	seenCommandsMu.Unlock()
	if err := verifyCommand(signTestCommand(t, priv, CommandPayload{ID: "job-3", Action: "check_updates", NodeID: "node-1", ExpiresAt: now.Add(time.Minute).Unix()}), "node-1", now); err == nil {
		t.Fatal("command accepted when seen-commands file is corrupt")
	}
}

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestVerifyManifest(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := TrustedPubKey
	t.Cleanup(func() { TrustedPubKey = old })
	TrustedPubKey = base64.StdEncoding.EncodeToString(pub)

	sum := sha256.Sum256([]byte("binary"))
	type manifestCase struct {
		data, sig []byte
		version   string
		build     string
	}
	signed := func(version, goos string, size, built int64) manifestCase {
		data, err := json.Marshal(agentManifest{Version: version, OS: goos, Arch: runtime.GOARCH, SHA256: hex.EncodeToString(sum[:]), Size: size, Built: built})
		if err != nil {
			t.Fatal(err)
		}
		return manifestCase{data, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data))), "abc", "1000"}
	}

	ok := signed("def", runtime.GOOS, 6, 2000)
	if _, err := verifyManifest(ok.data, ok.sig, "abc", "1000"); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	if _, err := verifyManifest(ok.data, ok.sig, "dev", "0"); err != nil {
		t.Fatalf("development build refused update: %v", err)
	}
	for name, tc := range map[string]manifestCase{
		"same version": {ok.data, ok.sig, "def", "1000"},
		"older build":  {ok.data, ok.sig, "abc", "2000"},
		"bad sig":      {ok.data, []byte(base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))), "abc", "1000"},
		"tampered":     {append([]byte(" "), ok.data...), ok.sig, "abc", "1000"},
		"wrong os":     signed("def", "plan9", 6, 2000),
		"oversized":    signed("def", runtime.GOOS, maxAgentBinaryBytes+1, 2000),
		"no version":   signed("", runtime.GOOS, 6, 2000),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := verifyManifest(tc.data, tc.sig, tc.version, tc.build); err == nil {
				t.Fatal("manifest accepted")
			}
		})
	}
}

// TestCommandMessageWireFormat pins the canonical encoding shared with the
// server (server/internal/cmdsign); both sides must produce identical bytes.
func TestCommandMessageWireFormat(t *testing.T) {
	msg, err := commandMessage(CommandPayload{ID: "job", Action: "apply_updates", Packages: []string{"a"}, NodeID: "n", ExpiresAt: 42})
	if err != nil {
		t.Fatal(err)
	}
	want := "rpatch-command-v1\n" + `{"id":"job","action":"apply_updates","packages":["a"],"pre_patch_script":"","post_patch_script":"","health_check_command":"","node_id":"n","expires_at":42}`
	if string(msg) != want {
		t.Fatalf("got %q\nwant %q", msg, want)
	}
}

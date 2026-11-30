package api

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstallerShellcheck lints the generated installer and the uninstall
// script it writes. CI runners ship shellcheck; elsewhere the test skips.
func TestInstallerShellcheck(t *testing.T) {
	bin, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck not installed")
	}
	script := generateLinuxScript("default", "2026-12-01T03:00:00Z", "nonce", "sig", "https://patch.example.com")
	start := strings.Index(script, "<<'UNINSTALL'\n")
	end := strings.Index(script, "\nUNINSTALL\n")
	if start < 0 || end < start {
		t.Fatal("installer has no uninstall script")
	}
	uninstall := script[start+len("<<'UNINSTALL'\n") : end+1]
	dir := t.TempDir()
	for name, body := range map[string]string{"install.sh": script, "uninstall.sh": uninstall} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		// #nosec G204 -- fixed binary and a file this test wrote.
		if out, err := exec.Command(bin, "-s", "sh", path).CombinedOutput(); err != nil {
			t.Errorf("shellcheck %s: %v\n%s", name, err, out)
		}
	}
}

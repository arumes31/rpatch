package identity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/arumes31/rpatch/agent/internal/state"
	"github.com/google/uuid"
)

var idFile string

func init() {
	if runtime.GOOS == "windows" {
		pd := os.Getenv("PROGRAMDATA")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		idFile = filepath.Join(pd, "rpatch", "node_id")
	} else {
		idFile = "/etc/rpatch/node_id"
	}
}

func GetOrGenerate() (string, error) {
	// #nosec G304 -- Fixed local identity path initialized from the service administrator environment, not network input.
	data, err := os.ReadFile(idFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Never overwrite node_id on transient I/O or permission errors.
		return "", fmt.Errorf("failed to read node ID from %s: %w", idFile, err)
	}
	if err == nil && len(data) > 0 {
		parsed := strings.TrimSpace(string(data))
		if _, err := uuid.Parse(parsed); err == nil {
			return parsed, nil
		}
	}

	newID := uuid.New().String()
	dir := filepath.Dir(idFile)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return newID, fmt.Errorf("failed to create %s directory: %v", dir, err)
	}
	if err := state.WriteFileAtomic(idFile, []byte(newID), 0600); err != nil {
		return newID, fmt.Errorf("failed to write node ID to %s: %v", idFile, err)
	}
	return newID, nil
}

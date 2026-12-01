package updater

import (
	"regexp"
	"strings"
)

// Package is one pending upgrade.
type Package struct {
	Name     string `json:"name"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
	Security bool   `json:"security,omitempty"`
}

// maxPackages caps the list sent to the controller.
const maxPackages = 300

var (
	// Inst libc6 [2.36-9] (2.36-9+deb12u1 Debian-Security:12/stable-security [amd64])
	aptInst = regexp.MustCompile(`^Inst (\S+)(?: \[([^\]]*)\])? \((\S+)(?: ([^\[)]*))?`)
	// busybox-1.36.1-r29   < 1.36.1-r31
	apkLine = regexp.MustCompile(`^(\S+)-([^-\s]+-r\d+)\s+<\s+(\S+)`)
)

// PendingPackages lists the upgrades in CheckUpdates output, or nil when
// the package manager's output format is not known.
func PendingPackages(pm PackageManager, output string) []Package {
	var parse func(string) (Package, bool)
	switch pm.(type) {
	case *AptManager:
		parse = func(l string) (Package, bool) {
			m := aptInst.FindStringSubmatch(l)
			if m == nil {
				return Package{}, false
			}
			return Package{Name: m[1], From: m[2], To: m[3], Security: strings.Contains(strings.ToLower(m[4]), "security")}, true
		}
	case *ApkManager:
		parse = func(l string) (Package, bool) {
			m := apkLine.FindStringSubmatch(l)
			if m == nil {
				return Package{}, false
			}
			return Package{Name: m[1], From: m[2], To: m[3]}, true
		}
	default:
		return nil
	}
	out := []Package{}
	for _, l := range strings.Split(output, "\n") {
		if p, ok := parse(strings.TrimSpace(l)); ok && len(out) < maxPackages {
			out = append(out, p)
		}
	}
	return out
}

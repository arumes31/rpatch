// Package proxy holds the reverse-proxy trust policy shared by the HTTP API
// and the WebSocket endpoint.
package proxy

import (
	"net"
	"net/http"
	"os"
	"strings"
)

// IsTrusted checks if the remote address matches TRUSTED_PROXY: a
// comma-separated list of IPs, CIDRs (e.g. a Docker network whose proxy IP
// changes) or hostnames.
func IsTrusted(remoteAddr string) bool {
	// Strip the port if present ("[fd00::2]:5555" -> "fd00::2").
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	hostIP := net.ParseIP(host)
	for _, trusted := range strings.Split(os.Getenv("TRUSTED_PROXY"), ",") {
		trusted = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(trusted), "["), "]")
		if trusted == "" {
			continue
		}
		if _, network, err := net.ParseCIDR(trusted); err == nil {
			if hostIP != nil && network.Contains(hostIP) {
				return true
			}
			continue
		}
		trustedIP := net.ParseIP(trusted)
		if hostIP == nil || trustedIP == nil {
			if host == trusted { // not an IP (a hostname): exact match
				return true
			}
			continue
		}
		if hostIP.Equal(trustedIP) {
			return true
		}
	}
	return false
}

// Scheme returns the scheme the client used to reach the server. The
// X-Forwarded-Proto header is only honored when the request comes from
// TRUSTED_PROXY.
func Scheme(r *http.Request) string {
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" && IsTrusted(r.RemoteAddr) {
		if strings.ToLower(proto) == "https" {
			return "https"
		}
		return "http"
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

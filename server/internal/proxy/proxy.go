// Package proxy holds the reverse-proxy trust policy shared by the HTTP API
// and the WebSocket endpoint.
package proxy

import (
	"net"
	"net/http"
	"os"
	"strings"
)

// IsTrusted checks if the remote address matches the TRUSTED_PROXY environment variable.
func IsTrusted(remoteAddr string) bool {
	trustedProxy := os.Getenv("TRUSTED_PROXY")
	if trustedProxy == "" {
		return false
	}
	// Strip the port if present ("[fd00::2]:5555" -> "fd00::2").
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	trustedProxy = strings.TrimSuffix(strings.TrimPrefix(trustedProxy, "["), "]")
	hostIP, trustedIP := net.ParseIP(host), net.ParseIP(trustedProxy)
	if hostIP == nil || trustedIP == nil {
		return host == trustedProxy // not an IP (a hostname): exact match
	}
	return hostIP.Equal(trustedIP)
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

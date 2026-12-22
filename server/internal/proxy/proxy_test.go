package proxy

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScheme(t *testing.T) {
	for _, tc := range []struct {
		name, trusted, remote, proto string
		tls                          bool
		want                         string
	}{
		{name: "plain", remote: "192.0.2.2:1234", want: "http"},
		{name: "direct TLS", remote: "192.0.2.2:1234", tls: true, want: "https"},
		{name: "untrusted forwarded header", trusted: "192.0.2.1", remote: "192.0.2.2:1234", proto: "https", want: "http"},
		{name: "trusted forwarded header", trusted: "192.0.2.1", remote: "192.0.2.1:1234", proto: "HTTPS", want: "https"},
		{name: "trusted forwarded http over TLS", trusted: "192.0.2.1", remote: "192.0.2.1:1234", proto: "http", tls: true, want: "http"},
		{name: "trusted forwarded comma list", trusted: "192.0.2.1", remote: "192.0.2.1:1234", proto: "http, https", want: "https"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TRUSTED_PROXY", tc.trusted)
			req := httptest.NewRequest(http.MethodGet, "http://controller.example/", nil)
			req.RemoteAddr = tc.remote
			req.Header.Set("X-Forwarded-Proto", tc.proto)
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			if got := Scheme(req); got != tc.want {
				t.Fatalf("Scheme()=%q want %q", got, tc.want)
			}
		})
	}

	t.Run("multi-header X-Forwarded-Proto uses rightmost", func(t *testing.T) {
		t.Setenv("TRUSTED_PROXY", "192.0.2.1")
		req := httptest.NewRequest(http.MethodGet, "http://controller.example/", nil)
		req.RemoteAddr = "192.0.2.1:1234"
		req.Header.Add("X-Forwarded-Proto", "http")
		req.Header.Add("X-Forwarded-Proto", "https")
		if got := Scheme(req); got != "https" {
			t.Fatalf("Scheme()=%q want https", got)
		}
		if got := LastForwarded(req.Header.Values("X-Forwarded-Proto")); got != "https" {
			t.Fatalf("LastForwarded()=%q want https", got)
		}
	})
}

func TestIsTrustedListAndCIDR(t *testing.T) {
	t.Setenv("TRUSTED_PROXY", "192.0.2.1, 172.18.0.0/16,fd00::/64")
	for remote, want := range map[string]bool{
		"192.0.2.1:1": true, "172.18.4.2:1": true, "[fd00::9]:1": true,
		"172.19.0.1:1": false, "192.0.2.2:1": false, "[fd01::1]:1": false,
	} {
		if got := IsTrusted(remote); got != want {
			t.Errorf("IsTrusted(%q)=%v want %v", remote, got, want)
		}
	}
}

func TestIsTrustedIPv6(t *testing.T) {
	for _, trusted := range []string{"fd00::2", "[fd00::2]", "fd00:0::2"} {
		t.Setenv("TRUSTED_PROXY", trusted)
		for remote, want := range map[string]bool{"[fd00::2]:5555": true, "fd00::2": true, "[fd00::3]:5555": false} {
			if got := IsTrusted(remote); got != want {
				t.Errorf("TRUSTED_PROXY=%q: IsTrusted(%q) = %v", trusted, remote, got)
			}
		}
	}
	t.Setenv("TRUSTED_PROXY", "proxy.local")
	if !IsTrusted("proxy.local:80") || IsTrusted("192.0.2.1:80") {
		t.Error("hostname proxy must match exactly")
	}
	t.Setenv("TRUSTED_PROXY", "192.0.2.1")
	if !IsTrusted("192.0.2.1:80") || !IsTrusted("192.0.2.1") {
		t.Error("IPv4 proxy not trusted")
	}
}

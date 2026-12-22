package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

var errNonPublicWebhook = errors.New("webhook destination is not a public address")

// Exclude special-use ranges beyond RFC1918/4193, including shared VPN space
// and IPv6 transition ranges that could carry embedded private IPv4 addresses.
var webhookDeniedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalUnicastV6 = netip.MustParsePrefix("2000::/3")

func publicWebhookIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
		return false
	}
	if addr.Is6() && !globalUnicastV6.Contains(addr) {
		return false
	}
	for _, prefix := range webhookDeniedNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// Resolve once, validate all addresses, then dial an address directly so a DNS
// change cannot turn a validated public hostname into an internal destination.
func dialWebhook(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	return dialWebhookAddresses(ctx, network, port, addresses, dialer.DialContext)
}

func dialWebhookAddresses(ctx context.Context, network, port string, addresses []net.IPAddr, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	if len(addresses) == 0 {
		return nil, fmt.Errorf("webhook destination has no addresses")
	}
	for _, addr := range addresses {
		if !publicWebhookIP(addr.IP) {
			return nil, errNonPublicWebhook
		}
	}
	var err error
	for i, addr := range addresses {
		actx := ctx
		cancel := func() {}
		// Cap each attempt so a blackholed first IP (e.g. IPv6) leaves room for fallback IPs.
		if len(addresses)-i > 1 {
			timeout := 3 * time.Second
			if dl, ok := ctx.Deadline(); ok {
				if rem := time.Until(dl) / time.Duration(len(addresses)-i); rem < timeout {
					timeout = max(rem, 200*time.Millisecond)
				}
			}
			actx, cancel = context.WithTimeout(ctx, timeout)
		}
		conn, dialErr := dial(actx, network, net.JoinHostPort(addr.IP.String(), port))
		cancel()
		if dialErr == nil {
			return conn, nil
		}
		err = dialErr
		if ctx.Err() != nil {
			break
		}
	}
	return nil, err
}

var webhookClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		DialContext:         dialWebhook,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	},
	// A configured webhook endpoint should not forward payloads to another URL.
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
}

package handlers

import (
	"net/http"
	"net/netip"
	"strings"
)

// Cloudflare's published edge ranges (https://www.cloudflare.com/ips/).
var cloudflareRanges = []netip.Prefix{
	netip.MustParsePrefix("173.245.48.0/20"),
	netip.MustParsePrefix("103.21.244.0/22"),
	netip.MustParsePrefix("103.22.200.0/22"),
	netip.MustParsePrefix("103.31.4.0/22"),
	netip.MustParsePrefix("141.101.64.0/18"),
	netip.MustParsePrefix("108.162.192.0/18"),
	netip.MustParsePrefix("190.93.240.0/20"),
	netip.MustParsePrefix("188.114.96.0/20"),
	netip.MustParsePrefix("197.234.240.0/22"),
	netip.MustParsePrefix("198.41.128.0/17"),
	netip.MustParsePrefix("162.158.0.0/15"),
	netip.MustParsePrefix("104.16.0.0/13"),
	netip.MustParsePrefix("104.24.0.0/14"),
	netip.MustParsePrefix("172.64.0.0/13"),
	netip.MustParsePrefix("131.0.72.0/22"),
	netip.MustParsePrefix("2400:cb00::/32"),
	netip.MustParsePrefix("2606:4700::/32"),
	netip.MustParsePrefix("2803:f800::/32"),
	netip.MustParsePrefix("2405:b500::/32"),
	netip.MustParsePrefix("2405:8100::/32"),
	netip.MustParsePrefix("2a06:98c0::/29"),
	netip.MustParsePrefix("2c0f:f248::/32"),
}

func isCloudflare(ip netip.Addr) bool {
	for _, p := range cloudflareRanges {
		if p.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

// realClientIP identifies the client for rate limiting. The app is reachable
// both through Cloudflare and directly on its fly.dev hostname, so
// CF-Connecting-IP counts only when the peer Fly saw is a Cloudflare edge.
func realClientIP(r *http.Request) string {
	// Fly-Client-IP is set by Fly's proxy, which overwrites any client value.
	if peer, err := netip.ParseAddr(r.Header.Get("Fly-Client-IP")); err == nil {
		if isCloudflare(peer) {
			if ip, err := netip.ParseAddr(r.Header.Get("CF-Connecting-IP")); err == nil {
				return ip.String()
			}
		}
		return peer.String()
	}
	// XFF: best-effort for self-hosted deployments behind nginx or other proxies.
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ",")
	if ip, err := netip.ParseAddr(strings.TrimSpace(first)); err == nil {
		return ip.String()
	}
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().String()
	}
	return r.RemoteAddr
}

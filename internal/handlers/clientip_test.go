package handlers

import (
	"net/http/httptest"
	"testing"
)

func TestRealClientIP_TrustsCloudflareHeaderOnlyFromCloudflare(t *testing.T) {
	for peer, want := range map[string]string{
		"172.64.1.1":   "203.0.113.7",
		"198.51.100.9": "198.51.100.9",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Fly-Client-IP", peer)
		r.Header.Set("CF-Connecting-IP", "203.0.113.7")
		if got := realClientIP(r); got != want {
			t.Errorf("peer %s: got %s, want %s", peer, got, want)
		}
	}
}

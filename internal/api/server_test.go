package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOriginOK(t *testing.T) {
	cases := []struct {
		origin, host string
		want         bool
	}{
		{"", "127.0.0.1:7878", true},
		{"http://127.0.0.1:7878", "127.0.0.1:7878", true},
		{"http://localhost:7878", "localhost:7878", true},
		{"http://[::1]:7878", "[::1]:7878", true},
		{"http://localhost.evil.com", "127.0.0.1:7878", false},
		{"http://127.0.0.1.evil.com", "127.0.0.1:7878", false},
		{"https://evil.com", "127.0.0.1:7878", false},
		{"", "evil.com:7878", false}, // DNS rebinding: loopback socket, foreign Host
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", "/rpc", nil)
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7878})))
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := originOK(r); got != c.want {
			t.Errorf("origin %q host %q: got %v want %v", c.origin, c.host, got, c.want)
		}
	}
}

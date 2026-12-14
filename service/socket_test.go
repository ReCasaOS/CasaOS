package service_test

import (
	"net/http"
	"testing"

	"github.com/ReCasaOS/CasaOS/service"
	"github.com/stretchr/testify/assert"
)

// RemoteAddr carries a port, and brackets for IPv6: the peer address must come out whole.
func TestGetIP(t *testing.T) {
	cases := []struct {
		name, remote, forwarded, want string
	}{
		{"IPv4 with port is left as it was", "192.168.1.5:5555", "", "192.168.1.5:5555"},
		{"IPv6 bracketed with port", "[2001:db8::1]:5555", "", "2001:db8::1"},
		{"IPv6 loopback", "[::1]:5555", "", "127.0.0.1"},
		{"IPv4-mapped IPv6 loopback", "[::ffff:127.0.0.1]:5555", "", "127.0.0.1"},
		{"X-Forwarded-For wins", "[2001:db8::1]:5555", "2001:db8::2, 10.0.0.1", "2001:db8::2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &http.Request{RemoteAddr: c.remote, Header: http.Header{}}
			if c.forwarded != "" {
				r.Header.Set("X-Forwarded-For", c.forwarded)
			}
			assert.Equal(t, c.want, service.GetIP(r))
		})
	}
}

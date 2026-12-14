package hostport_test

import (
	"testing"

	"github.com/discobox-ai/discobox/pkg/hostport"
)

// A port is the number Go's dialer reads it as, written the one way.
func TestPort(t *testing.T) {
	for _, tc := range []struct {
		port, want string
		ok         bool
	}{
		{"443", "443", true},
		{"0443", "443", true},
		{"0000443", "443", true},
		{"0", "0", true},
		{"65535", "65535", true},
		{"65536", "", false},
		{"", "", false},
		{"+443", "", false},
		{"-443", "", false},
		{"4_43", "", false},
		{"0x1bb", "", false},
		{" 443", "", false},
		{"https", "", false},
	} {
		got, ok := hostport.Port(tc.port)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Port(%q) = %q, %v, want %q, %v", tc.port, got, ok, tc.want, tc.ok)
		}
	}
}

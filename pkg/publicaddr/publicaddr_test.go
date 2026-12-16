package publicaddr

import (
	"net/netip"
	"testing"
)

func TestOnlyPublicUnicastIsPublic(t *testing.T) {
	for raw, public := range map[string]bool{
		"8.8.8.8": true, "100.128.0.1": true, "172.32.0.1": true, "2606:4700:4700::1111": true, "64:ff9b::808:808": true,
		"0.0.0.0": false, "0.0.0.1": false, "10.1.2.3": false, "100.64.0.1": false, "100.127.255.255": false,
		"127.0.0.1": false, "169.254.169.254": false, "172.31.0.1": false, "192.168.1.1": false, "224.0.0.1": false,
		"240.0.0.1": false, "255.255.255.255": false, "::ffff:10.0.0.1": false, "::": false, "::1": false,
		"64:ff9b:1::a00:1": false, "fd00::1": false, "fe80::1": false, "fe80::1%eth0": false, "ff02::1": false,
	} {
		if got := Is(netip.MustParseAddr(raw)); got != public {
			t.Errorf("Is(%s) = %v, want %v", raw, got, public)
		}
	}
	if Is(netip.Addr{}) {
		t.Error("no address is public")
	}
}

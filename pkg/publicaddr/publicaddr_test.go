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
		"64:ff9b:1::a00:1": false, "64:ff9b::a00:1": false, "64:ff9b::a9fe:a9fe": false, "64:ff9b::7f00:1": false, "64:ff9b::c0a8:101": false, "64:ff9b::6440:1": false, "64:ff9b::ac10:1": false, "fd00::1": false, "fe80::1": false, "fe80::1%eth0": false, "ff02::1": false,
	} {
		if got := Is(netip.MustParseAddr(raw)); got != public {
			t.Errorf("Is(%s) = %v, want %v", raw, got, public)
		}
	}
	if Is(netip.Addr{}) {
		t.Error("no address is public")
	}
}

// Every range that is not public is written out here, apart from the list the
// code keeps, so an edit to that list changes what this test says.
func TestNotPublicNamesEveryRangeThatMustBeRefused(t *testing.T) {
	want := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4", "::/128", "::1/128", "64:ff9b:1::/48", "fc00::/7",
		"fe80::/10", "ff00::/8",
		"64:ff9b::a00:0/104", "64:ff9b::6440:0/106", "64:ff9b::7f00:0/104", "64:ff9b::a9fe:0/112",
		"64:ff9b::ac10:0/108", "64:ff9b::c0a8:0/112", "64:ff9b::e000:0/100", "64:ff9b::f000:0/100", "64:ff9b::/104",
	}
	got := map[string]bool{}
	for _, p := range NotPublic() {
		got[p.String()] = true
	}
	for _, w := range want {
		if !got[netip.MustParsePrefix(w).String()] {
			t.Errorf("%s is not refused", w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d ranges are refused, want %d", len(got), len(want))
	}
}

func TestLinkLocalOrMetadataIsEitherFamilyMappedOrNAT64(t *testing.T) {
	for raw, want := range map[string]bool{
		"169.254.169.254": true, "169.254.0.1": true, "::ffff:169.254.169.254": true, "64:ff9b::a9fe:a9fe": true,
		"fe80::1": true, "fe80::1%eth0": true, "febf::1": true, "fd00:ec2::254": true, "fd00:ec2::253": false,
		"fd20:ce::254": true, "fd20:ce::253": false, "100.100.100.200": true, "::ffff:100.100.100.200": true,
		"64:ff9b::6464:64c8": true, "100.100.100.201": false, "100.64.0.1": false,
		"10.0.0.1": false, "172.17.0.1": false, "192.168.1.1": false, "fd00::1": false, "fec0::1": false,
		"127.0.0.1": false, "::1": false, "8.8.8.8": false, "64:ff9b::808:808": false, "64:ff9b::a00:1": false,
		"224.0.0.1": false, "ff02::1": false,
	} {
		if got := LinkLocalOrMetadata(netip.MustParseAddr(raw)); got != want {
			t.Errorf("LinkLocalOrMetadata(%s) = %v, want %v", raw, got, want)
		}
	}
	if LinkLocalOrMetadata(netip.Addr{}) {
		t.Error("no address is link-local")
	}
	// Every range is written out here, apart from the list the code keeps.
	want := []string{"169.254.0.0/16", "100.100.100.200/32", "fe80::/10", "fd00:ec2::254/128", "fd20:ce::254/128", "64:ff9b::a9fe:0/112", "64:ff9b::6464:64c8/128"}
	got := LinkLocalOrMetadataRanges()
	if len(got) != len(want) {
		t.Fatalf("ranges = %v, want %v", got, want)
	}
	for i, w := range want {
		if got[i] != netip.MustParsePrefix(w) {
			t.Errorf("range %d = %s, want %s", i, got[i], w)
		}
	}
}

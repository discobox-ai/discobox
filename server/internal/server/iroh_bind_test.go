package server

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/irohd"
)

// A server in a container is reached on the one UDP port its runtime
// publishes. Configured sockets are bound exactly, and the port remembered
// from the last start is not offered first, because it would win over the
// configured one. Unconfigured, the remembered port is still preferred.
func TestIrohBindAddrsReplaceTheRememberedSockets(t *testing.T) {
	dataDir := t.TempDir()
	remembered := []netip.AddrPort{netip.MustParseAddrPort("0.0.0.0:41234")}
	if err := irohd.RememberSockets(dataDir, nil, remembered); err != nil {
		t.Fatalf("RememberSockets() error = %v", err)
	}

	bind, preferred, err := irohBindAddrs(dataDir, config.IrohSettings{BindAddrs: []string{"0.0.0.0:18081", "[::]:18081"}})
	if err != nil {
		t.Fatalf("irohBindAddrs() error = %v", err)
	}
	want := []netip.AddrPort{netip.MustParseAddrPort("0.0.0.0:18081"), netip.MustParseAddrPort("[::]:18081")}
	if !slices.Equal(bind, want) || len(preferred) != 0 {
		t.Fatalf("configured: bind %v, preferred %v; want bind %v and no preference", bind, preferred, want)
	}

	bind, preferred, err = irohBindAddrs(dataDir, config.IrohSettings{})
	if err != nil {
		t.Fatalf("irohBindAddrs() unconfigured error = %v", err)
	}
	if len(bind) != 0 || !slices.Equal(preferred, remembered) {
		t.Fatalf("unconfigured: bind %v, preferred %v; want iroh's own sockets, preferring %v", bind, preferred, remembered)
	}
}

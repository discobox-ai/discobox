//go:build windows

package wslcsession

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// A Winsock failure inside a guest call reaches the server as
// HRESULT_FROM_WIN32(WSAEOPNOTSUPP). Printed bare, it sends whoever reads the
// log looking at discobox or WSL rather than at the third-party network
// component that usually causes it.
func TestHRESULTErrorNamesWinsockOperationNotSupported(t *testing.T) {
	code := uint32(0x8007273D)
	err := hresultError(int32(code))
	if !strings.Contains(err.Error(), "WSAEOPNOTSUPP") {
		t.Fatalf("Error() = %q, want it to name WSAEOPNOTSUPP", err.Error())
	}
}

// The explanation names every layered provider and what to do about it, and
// still matches as the HRESULT it explains, so callers comparing codes are
// unaffected.
func TestLSPErrorNamesTheProvidersAndTheFix(t *testing.T) {
	code := hrWSAEOPNOTSUPP
	base := hresultError(int32(code))
	err := lspError(base, []string{"ASProxy64.dll", "other.dll"})
	msg := err.Error()
	for _, want := range []string{"HRESULT 0x8007273D", "WSAEOPNOTSUPP", "ASProxy64.dll, other.dll",
		"components", "discobox-server.exe", "VPN and proxy software on Windows"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Error() = %q, want it to contain %q", msg, want)
		}
	}
	if !isHRESULT(err, hrWSAEOPNOTSUPP) {
		t.Errorf("isHRESULT(%v, WSAEOPNOTSUPP) = false, want true", err)
	}
	if one := lspError(base, []string{"ASProxy64.dll"}).Error(); !strings.Contains(one, "a third-party network component (ASProxy64.dll)") {
		t.Errorf("Error() = %q, want it to name the one component in the singular", one)
	}
}

// Only WSAEOPNOTSUPP is explained; any other failure is the caller's own, and
// comes back as it was.
func TestWinsockErrorLeavesOtherFailuresUnchanged(t *testing.T) {
	code := hrRPCXBadStubData
	other := hresultError(int32(code))
	if got := winsockError(other); got != error(other) {
		t.Fatalf("winsockError(%v) = %v, want it unchanged", other, got)
	}
	plain := errors.New("boom")
	if got := winsockError(plain); got != plain {
		t.Fatalf("winsockError(%v) = %v, want it unchanged", plain, got)
	}
}

// The catalog walk runs against the real Winsock catalog, which on a stock
// machine has no layered provider. What it proves is that the call, its
// buffer sizing and the WSAPROTOCOL_INFOW layout hold, and that an HRESULT
// failure on such a machine still names its code.
func TestLayeredWinsockProvidersReadsTheCatalog(t *testing.T) {
	var data windows.WSAData
	if err := windows.WSAStartup(0x0202, &data); err != nil {
		t.Fatalf("WSAStartup: %v", err)
	}
	t.Cleanup(func() { _ = windows.WSACleanup() })

	protocols, err := winsockCatalog()
	if err != nil {
		t.Fatalf("winsockCatalog: %v", err)
	}
	if len(protocols) == 0 {
		t.Fatal("winsockCatalog returned no entries; every Windows machine has the base TCP/IP providers")
	}
	names, err := layeredWinsockProviders()
	if err != nil {
		t.Fatalf("layeredWinsockProviders: %v", err)
	}
	t.Logf("%d catalog entries, layered providers: %q", len(protocols), names)

	err = hrErr(uintptr(hrWSAEOPNOTSUPP))
	if !isHRESULT(err, hrWSAEOPNOTSUPP) || !strings.Contains(err.Error(), "WSAEOPNOTSUPP") {
		t.Fatalf("hrErr(WSAEOPNOTSUPP) = %v, want it to match and name the code", err)
	}
}

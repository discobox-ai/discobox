//go:build windows

package wslcsession

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procWSCGetProviderPath = ws2_32.NewProc("WSCGetProviderPath")

// winsockError explains WSAEOPNOTSUPP, which a guest call comes back as when
// a third-party Winsock layered service provider (LSP) is loaded into this
// process: the process and stdio handles the service returns are Winsock
// sockets, and an LSP in the chain refuses to take them over. VPN and proxy
// tools install these, and WSL exempts only its own executables from them, so
// the bare HRESULT sends whoever reads it looking at discobox or WSL. The
// catalog is read only when the error happens: nothing else needs it.
//
// The layered providers are named when any are found. When the catalog has
// none, or cannot be read, the error still says what the code means, which
// hresultError does on its own. Every other failure is returned unchanged.
func winsockError(err error) error {
	if !isHRESULT(err, hrWSAEOPNOTSUPP) {
		return err
	}
	names, lookupErr := layeredWinsockProviders()
	if lookupErr != nil || len(names) == 0 {
		return err
	}
	return lspError(err, names)
}

// lspError words the explanation for the layered providers names, apart from
// the catalog lookup so a test can check it without one installed.
func lspError(err error, names []string) error {
	component := "a third-party network component (" + strings.Join(names, ", ") + ")"
	if len(names) > 1 {
		component = "third-party network components (" + strings.Join(names, ", ") + ")"
	}
	return fmt.Errorf("%w: %s in the Windows network stack is blocking WSL from handing this "+
		"process its sockets; VPN and proxy tools often install one. Exempt discobox-server.exe "+
		"from it, or uninstall it, then restart the discobox server (see \"VPN and proxy software on "+
		"Windows\" in the getting-started guide)", err, component)
}

// layeredWinsockProviders names the layered service providers in this
// process's Winsock catalog, by the DLL that implements each, in catalog
// order. A layered entry is one whose protocol chain is not a single base
// provider: the layer itself (ChainLen 0) or a chain running through one
// (ChainLen above 1). Windows installs none of these itself.
func layeredWinsockProviders() ([]string, error) {
	protocols, err := winsockCatalog()
	if err != nil {
		return nil, err
	}
	var names []string
	seen := map[string]bool{}
	for i := range protocols {
		p := &protocols[i]
		if p.ProtocolChain.ChainLen == windows.BASE_PROTOCOL {
			continue
		}
		name := winsockProviderDLL(&p.ProviderId)
		if name == "" {
			name = windows.UTF16ToString(p.ProtocolName[:])
		}
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, name)
	}
	return names, nil
}

// winsockCatalog returns every entry of this process's Winsock catalog.
// Winsock has to be started. It is before anything here runs: this package
// imports net, whose init starts it (poll.InitWSA).
func winsockCatalog() ([]windows.WSAProtocolInfo, error) {
	var size uint32
	_, err := windows.WSAEnumProtocols(nil, nil, &size)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, windows.WSAENOBUFS) {
		return nil, fmt.Errorf("WSAEnumProtocols: %w", err)
	}
	// The catalog can grow between the two calls; ask again until it fits.
	for range 3 {
		protocols := make([]windows.WSAProtocolInfo, size/uint32(unsafe.Sizeof(windows.WSAProtocolInfo{}))+1)
		size = uint32(len(protocols)) * uint32(unsafe.Sizeof(windows.WSAProtocolInfo{}))
		n, err := windows.WSAEnumProtocols(nil, &protocols[0], &size)
		if err == nil {
			return protocols[:n], nil
		}
		if !errors.Is(err, windows.WSAENOBUFS) {
			return nil, fmt.Errorf("WSAEnumProtocols: %w", err)
		}
	}
	return nil, errors.New("WSAEnumProtocols: the catalog kept growing")
}

// winsockProviderDLL returns the file name of the DLL implementing the
// provider id, or "" when Winsock cannot say. The registered path may hold
// unexpanded variables (%SystemRoot%\system32\…); only its file name is used.
func winsockProviderDLL(id *windows.GUID) string {
	var path [windows.MAX_PATH]uint16
	length := int32(len(path))
	var errno int32
	r, _, _ := procWSCGetProviderPath.Call(
		uintptr(unsafe.Pointer(id)),
		uintptr(unsafe.Pointer(&path[0])),
		uintptr(unsafe.Pointer(&length)),
		uintptr(unsafe.Pointer(&errno)))
	if int32(r) != 0 {
		return ""
	}
	p := windows.UTF16ToString(path[:])
	if p == "" {
		return ""
	}
	return filepath.Base(p)
}

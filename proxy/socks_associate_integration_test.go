package proxy

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// SOCKS carries CONNECT only: the allow list and the audit judge one request,
// and UDP ASSOCIATE would relay datagrams that neither sees.
func TestSOCKSProxyRefusesUDPAssociate(t *testing.T) {
	for name, allow := range map[string]map[string][]string{
		"unrestricted":      nil,
		"restricted-star":   {"sandbox-1": {"*"}},
		"restricted-cidr":   {"sandbox-1": {"0.0.0.0/0"}},
		"restricted-ip":     {"sandbox-1": {"127.0.0.1"}},
		"restricted-a-name": {"sandbox-1": {"example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			dir := t.TempDir()
			prepared, err := PrepareCertificates(PrepareOptions{
				Dir:         filepath.Join(dir, "certs"),
				ProxyURL:    "https://127.0.0.1:0",
				ServerHosts: []string{"127.0.0.1"},
				ClientIDs:   []string{"sandbox-1"},
			})
			if err != nil {
				t.Fatal(err)
			}
			server, err := NewServer(ctx, Config{
				ListenAddress:             "127.0.0.1:0",
				AllowLoopbackDestinations: true,
				CertDir:                   prepared.Bundle.Dir,
				DatabaseDSN:               filepath.Join(dir, "audit.db"),
				Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
				Allowlist:                 AllowlistConfig{Clients: allow},
			}, prepared.Bundle, nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = server.ListenAndServe() }()
			t.Cleanup(func() { _ = server.Close() })
			addr := waitForAddr(t, server)

			// Where the datagram is addressed. 127.0.0.1 alone: macOS sets up
			// no other loopback address by default.
			target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer target.Close()

			// The request's address is the client's to choose.
			source := []byte{0, 0, 0, 0}
			if name == "restricted-ip" {
				source = []byte{127, 0, 0, 1}
			}
			conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			request := append([]byte{5, 1, 0, 5, 3, 0, 1}, source...)
			if _, err := conn.Write(append(request, 0, 0)); err != nil {
				t.Fatal(err)
			}
			greeting := make([]byte, 2)
			if _, err := io.ReadFull(conn, greeting); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, 10)
			if _, err := io.ReadFull(conn, reply); err != nil {
				t.Fatal(err)
			}
			if reply[1] != 0 {
				return // refused
			}

			relay := &net.UDPAddr{IP: net.IP(reply[4:8]), Port: int(reply[8])<<8 | int(reply[9])}
			client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			port := target.LocalAddr().(*net.UDPAddr).Port
			datagram := append([]byte{0, 0, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port)}, "relayed"...)
			if _, err := client.WriteToUDP(datagram, relay); err != nil {
				t.Fatal(err)
			}
			_ = target.SetReadDeadline(time.Now().Add(5 * time.Second))
			buf := make([]byte, 64)
			n, _, err := target.ReadFromUDP(buf)
			t.Fatalf("UDP ASSOCIATE accepted (relay %s); destination received %q, %v", relay, buf[:n], err)
		})
	}
}

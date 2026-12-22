package proxy

import (
	"bytes"
	"net"
)

// sshIdentification is how both ends of an SSH connection open it (RFC 4253
// §4.2): each sends its identification string as soon as it connects.
var sshIdentification = []byte("SSH-")

// sniffSSH reads the first bytes each end of a SOCKS connection sends, and
// reports whether it carries SSH: the client opening with an identification
// string, or the server doing so while the client is still silent (ADR
// 26-12-12-398 §5). The server's word is enough: a client that reads the
// server's identification before sending its own (ssh-keyscan, a banner
// probe) is otherwise never answered, since what the server sent is held
// here. The pool sends the client its own identification once it terminates.
// The connections it returns give back what it read, in order, before
// reading on.
func sniffSSH(client, server net.Conn) (bool, net.Conn, net.Conn) {
	c := newSSHPeekedConn(client)
	s := newSSHPeekedConn(server)
	select {
	case first := <-c.first:
		c.settle(first)
		return bytes.HasPrefix(first.data, sshIdentification), c, s
	case first := <-s.first:
		s.settle(first)
		return bytes.HasPrefix(first.data, sshIdentification), c, s
	}
}

type peekRead struct {
	data []byte
	err  error
}

// sshPeekedConn reads its connection's first bytes on its own until they are
// enough to tell whether they open with an SSH identification string, and
// hands them back to the first Read after.
type sshPeekedConn struct {
	net.Conn
	first   chan peekRead
	settled bool
	buf     []byte
	err     error
}

func newSSHPeekedConn(conn net.Conn) *sshPeekedConn {
	p := &sshPeekedConn{Conn: conn, first: make(chan peekRead, 1)}
	go func() {
		var got []byte
		chunk := make([]byte, 512)
		for len(got) < len(sshIdentification) && bytes.HasPrefix(sshIdentification, got) {
			n, err := conn.Read(chunk)
			got = append(got, chunk[:n]...)
			if err != nil {
				p.first <- peekRead{data: got, err: err}
				return
			}
		}
		p.first <- peekRead{data: got}
	}()
	return p
}

func (p *sshPeekedConn) settle(first peekRead) {
	p.settled = true
	p.buf, p.err = first.data, first.err
}

func (p *sshPeekedConn) Read(b []byte) (int, error) {
	if !p.settled {
		p.settle(<-p.first)
	}
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	if p.err != nil {
		err := p.err
		p.err = nil
		return 0, err
	}
	return p.Conn.Read(b)
}

// CloseWrite half-closes the connection where it can, and closes it where it
// cannot, as closeWrite does: a nil from a connection that cannot would tell
// splice the far end saw EOF when it never did.
func (p *sshPeekedConn) CloseWrite() error {
	if cw, ok := p.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return p.Close()
}

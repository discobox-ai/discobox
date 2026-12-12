package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshKnownHosts is the pool's own record of SSH remotes' host keys (ADR
// 26-12-02-744 §5): the first key a remote shows for a host and port is
// recorded, and a different one later is refused, as OpenSSH's accept-new.
// It is kept in an OpenSSH known_hosts file when path is set, which two
// proxies of the pool share across a handover: a key the memory does not
// hold is checked against the file read again, and a line is only ever
// appended, and synced before the key it records is trusted.
type sshKnownHosts struct {
	path string
	mu   sync.Mutex
	keys map[string][]ssh.PublicKey
}

// sshHostVerdict is what the record said about a remote's key.
type sshHostVerdict string

const (
	sshHostRecorded sshHostVerdict = "recorded"
	sshHostMatched  sshHostVerdict = "matched"
	sshHostRefused  sshHostVerdict = "refused"
)

func newSSHKnownHosts(path string) (*sshKnownHosts, error) {
	k := &sshKnownHosts{path: path, keys: map[string][]ssh.PublicKey{}}
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.load(); err != nil {
		return nil, err
	}
	return k, nil
}

// load reads the file into keys. A line it cannot read is skipped: one bad
// line must not refuse every remote. A file that is gone records nothing, as
// an operator who deletes it to clear every pin means: check records a key
// on disk before it trusts one, so memory never holds a key the file lost.
func (k *sshKnownHosts) load() error {
	if k.path == "" {
		return nil
	}
	data, err := os.ReadFile(k.path)
	if errors.Is(err, fs.ErrNotExist) {
		k.keys = map[string][]ssh.PublicKey{}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read SSH known hosts: %w", err)
	}
	keys := map[string][]ssh.PublicKey{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		marker, hosts, key, _, _, err := ssh.ParseKnownHosts(scanner.Bytes())
		if err != nil || marker != "" {
			continue
		}
		for _, host := range hosts {
			keys[host] = appendKey(keys[host], key)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read SSH known hosts: %w", err)
	}
	k.keys = keys
	return nil
}

// algorithms are the host key algorithms of the keys recorded for address,
// so the remote is asked for a key of a type the record can check; nil when
// none is recorded, which leaves the client's own preference. It reads the
// file again first, so a line an operator removed for a remote whose key
// changed no longer holds the remote to the old key's type; a file it cannot
// read leaves what memory holds, and check, which reads it too, refuses.
func (k *sshKnownHosts) algorithms(address string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	_ = k.load()
	var algorithms []string
	for _, key := range k.keys[knownhosts.Normalize(address)] {
		algorithms = append(algorithms, hostKeyAlgorithms(key.Type())...)
	}
	return algorithms
}

// sshHostPlainKey is the key a host certificate certifies, or key itself.
func sshHostPlainKey(key ssh.PublicKey) ssh.PublicKey {
	if cert, ok := key.(*ssh.Certificate); ok {
		return cert.Key
	}
	return key
}

// hostKeyAlgorithms are the algorithms a host can prove keyType with: the
// key's own, then a certificate of it, which the record checks by the key it
// certifies.
func hostKeyAlgorithms(keyType string) []string {
	switch keyType {
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA,
			ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSAv01}
	case ssh.KeyAlgoED25519:
		return []string{keyType, ssh.CertAlgoED25519v01}
	case ssh.KeyAlgoECDSA256:
		return []string{keyType, ssh.CertAlgoECDSA256v01}
	case ssh.KeyAlgoECDSA384:
		return []string{keyType, ssh.CertAlgoECDSA384v01}
	case ssh.KeyAlgoECDSA521:
		return []string{keyType, ssh.CertAlgoECDSA521v01}
	case ssh.KeyAlgoSKED25519:
		return []string{keyType, ssh.CertAlgoSKED25519v01}
	case ssh.KeyAlgoSKECDSA256:
		return []string{keyType, ssh.CertAlgoSKECDSA256v01}
	}
	return []string{keyType}
}

// check records key for address when nothing is recorded for it, and
// otherwise reports whether it is one of the keys recorded.
//
// Any answer but a match in memory reads the file again first: another proxy
// of the pool may have recorded the host since this one read it, and an
// operator may have removed a line for a remote whose key changed, which must
// take effect on the next connect rather than at a restart.
//
// A host certificate is checked by the key it certifies, as OpenSSH's
// accept-new records plain keys only: a remote whose certificate is reissued
// keeps its key, and the record still matches it.
func (k *sshKnownHosts) check(address string, key ssh.PublicKey) (sshHostVerdict, error) {
	key = sshHostPlainKey(key)
	host := knownhosts.Normalize(address)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.holds(host, key) {
		return sshHostMatched, nil
	}
	if err := k.load(); err != nil {
		return sshHostRefused, err
	}
	if k.holds(host, key) {
		return sshHostMatched, nil
	}
	if recorded := k.keys[host]; len(recorded) > 0 {
		return sshHostRefused, fmt.Errorf("the host key of %s is not the one this pool recorded for it (%s); it may have changed, or something else answered",
			address, ssh.FingerprintSHA256(recorded[0]))
	}
	if k.path != "" {
		if err := k.appendLine(knownhosts.Line([]string{host}, key) + "\n"); err != nil {
			return sshHostRefused, fmt.Errorf("record SSH host key: %w", err)
		}
	}
	k.keys[host] = appendKey(k.keys[host], key)
	return sshHostRecorded, nil
}

// holds reports whether key is one recorded for host. The caller holds k.mu.
func (k *sshKnownHosts) holds(host string, key ssh.PublicKey) bool {
	for _, known := range k.keys[host] {
		if bytes.Equal(known.Marshal(), key.Marshal()) {
			return true
		}
	}
	return false
}

// appendLine appends one line to the record and syncs it before the key is
// trusted. The record is appended to, never staged and renamed as
// pkg/fsdurable writes a file: the pool's two proxies append to it across a
// handover, and a rewrite by one would drop a line the other appended. So the
// sync is its own: the file's, and its directory's when the file is new. A
// file an operator edited may end without a newline, which would join the
// line onto their last one and leave both unreadable, so the line then starts
// with one.
func (k *sshKnownHosts) appendLine(line string) error {
	_, statErr := os.Stat(k.path)
	created := errors.Is(statErr, fs.ErrNotExist)
	f, err := os.OpenFile(k.path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if info, statErr := f.Stat(); statErr != nil {
		err = statErr
	} else if info.Size() > 0 {
		last := make([]byte, 1)
		if _, err = f.ReadAt(last, info.Size()-1); err == nil && last[0] != '\n' {
			line = "\n" + line
		}
	}
	if err != nil {
		_ = f.Close()
		return err
	}
	// One write of one line, appended: a reader in the other proxy sees it
	// whole or not at all.
	_, err = f.WriteString(line)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil && created {
		err = fsdurable.SyncDir(filepath.Dir(k.path))
	}
	return err
}

func appendKey(keys []ssh.PublicKey, key ssh.PublicKey) []ssh.PublicKey {
	for _, known := range keys {
		if bytes.Equal(known.Marshal(), key.Marshal()) {
			return keys
		}
	}
	return append(keys, key)
}

// sshAddress is host and port as the record keys them: lowercase, without a
// trailing dot, as policy names a host.
func sshAddress(host string, port int) string {
	return net.JoinHostPort(strings.TrimSuffix(strings.ToLower(host), "."), fmt.Sprint(port))
}

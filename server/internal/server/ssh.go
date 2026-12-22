package server

import (
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/discobox/server/internal/service"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/sshd"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// sshIngress is what GET /api/ssh serves: the public half of the host key clients
// pin.
//
// There is nothing else to discover. SSH reaches this server one way, over the
// transport the API already answers on (`GET /api/ssh/connect`), so every server
// serves it and none of them has an address of its own to advertise
// (ADR 0057).
func sshIngress(hostKey ssh.Signer) services.SSHIngress {
	return services.SSHIngress{
		HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey.PublicKey()))),
	}
}

// newSSHServer builds the sshd behind `GET /api/ssh/connect`.
func newSSHServer(dataDir string, hostKey ssh.Signer, appServices services.Services, appStore *store.Store, grants *sshd.Grants) (*sshd.Server, error) {
	server, err := sshd.NewServer(sshd.Options{
		HostKey:       hostKey,
		DataDir:       dataDir,
		Store:         appStore,
		Sandboxes:     appServices.Sandboxes,
		DefaultUserID: service.DefaultUserID,
		Grants:        grants,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize SSH server: %w", err)
	}
	return server, nil
}

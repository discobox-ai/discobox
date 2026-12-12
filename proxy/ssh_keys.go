package proxy

import (
	"context"

	"github.com/discobox-ai/discobox/proxy/internal/secrets"
	"golang.org/x/crypto/ssh"
)

// sshSwapperKeys are a client's SSH keys as the swapper holds them: each
// identity's handle authorized against its binding's SSH routes for the host
// and port,
// then its key resolved through the swap cache (ADR 26-12-12-398 §4).
type sshSwapperKeys struct {
	swapper *secrets.Swapper
}

func (k sshSwapperKeys) sshSigners(ctx context.Context, clientID, host string, port int) ([]sshIdentitySigner, []sshIdentityRefusal) {
	if k.swapper == nil || clientID == "" {
		return nil, nil
	}
	var signers []sshIdentitySigner
	var refusals []sshIdentityRefusal
	for _, handle := range k.swapper.SSHHandles(clientID) {
		bindingID := k.swapper.SSHBinding(clientID, handle)
		verdict, err := k.swapper.Authorize(ctx, secrets.AuthorizeRequest{
			ClientID: clientID, Host: host, Port: port, SSH: true, Sentinels: []string{handle},
		})
		switch {
		case err != nil:
			refusals = append(refusals, sshIdentityRefusal{bindingID: bindingID, reason: "the SSH key's binding could not be authorized"})
			continue
		case !verdict.Allow:
			// A key whose routes don't name the host is not offered, and
			// says why only when no other key is.
			refusals = append(refusals, sshIdentityRefusal{bindingID: bindingID, reason: verdict.Reason})
			continue
		}
		value, secretID, ok := k.swapper.SSHValue(ctx, clientID, handle, host, port)
		if !ok {
			refusals = append(refusals, sshIdentityRefusal{bindingID: bindingID, secretID: secretID, reason: "the SSH key's binding could not be resolved"})
			continue
		}
		signer, err := ssh.ParsePrivateKey([]byte(value))
		if err != nil {
			refusals = append(refusals, sshIdentityRefusal{bindingID: bindingID, secretID: secretID, reason: "the bound SSH key is not one the pool can use"})
			continue
		}
		signers = append(signers, sshIdentitySigner{bindingID: bindingID, secretID: secretID, signer: signer})
	}
	return signers, refusals
}

package sandboxruntime

import (
	"errors"
	"fmt"
	"slices"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Fencing is how a driver holds a sandbox's machine to its pool, and so how
// it carries a pool at all (ADR 26-11-11-963 §5, ADR 26-11-16-619 §1). It is
// decided from what disco-vm reports of the driver, never from its name, by
// PoolFencing, which the server's pool create and machine, and the pool
// agent's hop and runtime, all ask.
type Fencing string

const (
	// FencedOnNetwork isolates a sandbox's machine on a network it shares
	// only with its pool's machine, stripped of what the driver gives a
	// machine (boxd).
	FencedOnNetwork Fencing = "network"
	// FencedAtEdge is the third way: a machine on no network of the
	// caller's, holding nothing of the account, its egress fenced to the
	// pool's public host with no resolver answering, and its URL answering
	// only a credential the provider's edge checks (archil).
	FencedAtEdge Fencing = "edge"
)

// PoolFencing is how a driver whose capabilities are caps fences a pool's
// sandboxes, or why it carries no pool: what it lacks for each way. A driver
// that does both is taken on its networks. A held driver's way, a sandbox
// with no network device and the server's peer forward (963 §5), is not
// asked here: no pool reaches one yet.
func PoolFencing(driver string, caps machine.Capabilities) (Fencing, error) {
	// Every way fences a machine's egress to a list: the host its hop is
	// reached at. The network way also strips the account from the machine
	// (DRAFT WORKAROUND below: the edge way no longer does).
	var both []error
	if !slices.Contains(caps.Egress, machine.EgressAllow) {
		both = append(both, errors.New("cannot fence a sandbox's machine's egress to its pool"))
	}
	if len(both) == 0 && caps.Networks && caps.Bare.Strips() {
		return FencedOnNetwork, nil
	}
	// DRAFT WORKAROUND (daytona): the edge way no longer needs Bare.Strips()
	// or close-dns, so a driver that has neither (daytona: BareNever, its
	// guest always holds DAYTONA_SANDBOX_ID and Daytona's daemon; its
	// resolver answers allowed names) still carries a pool. Its sandboxes'
	// machines then hold something of the account and can resolve names.
	// Done only to run daytona end to end in a dev instance; the real route
	// is ADR 26-12-01-532's members (discobox ADR 26-11-24-077).
	var edge []error
	if !caps.URLs.Credential {
		edge = append(edge, errors.New("no URL that answers only a credential its provider checks"))
	}
	if len(both) == 0 && len(edge) == 0 {
		return FencedAtEdge, nil
	}
	missing := both
	if len(both) == 0 {
		// Only the way-specific lacks remain: one for each way.
		missing = []error{
			errors.New("cannot place a sandbox's machine on a network of its pool's"),
			fmt.Errorf("cannot fence one at its provider's edge: %w", errors.Join(edge...)),
		}
	}
	return "", fmt.Errorf("the %s driver cannot carry a machine pool: %w", driver, errors.Join(missing...))
}

package sandboxruntime

import (
	"errors"
	"fmt"
	"slices"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Fencing is how a driver holds a sandbox's machine to its pool, and so how
// it carries a pool at all (ADR 26-11-11-963 §5, ADR 26-11-16-619 §1). It is
// decided from what disco-vm reports of the driver, never from its name
// (daytona aside, daytonaEdge), by PoolFencing, which the server's pool
// create and machine, and the pool agent's hop and runtime, all ask.
type Fencing string

const (
	// FencedOnNetwork isolates a sandbox's machine on a network it shares
	// only with its pool's machine, stripped of what the driver gives a
	// machine (boxd).
	FencedOnNetwork Fencing = "network"
	// FencedAtEdge is the third way: a machine on no network of the
	// caller's, holding nothing of the account, its egress fenced to the
	// pool's public host with no resolver answering, and its URL answering
	// only a credential the provider's edge checks (archil); daytona alone
	// is taken with DNS open and its account's marks in the guest (ADR
	// 26-12-10-771).
	FencedAtEdge Fencing = "edge"
)

// Fence is how a driver holds a pool's sandboxes: its way, and whether the
// fence it gives a sandbox's machine closes DNS. PoolFencing decides both,
// and the pool agent's hop and the machine runtime read them, deciding
// nothing of their own (pool-agent/REVIEW.md).
type Fence struct {
	Way Fencing
	// CloseDNS is whether a sandbox's egress fence closes DNS, so no
	// resolver answers its guest: at the edge, on every driver but daytona
	// while it reports no close-dns (daytonaEdge). On networks the pool's
	// DNS stub answers, and it is false.
	CloseDNS bool
}

// daytonaEdge names the drivers ADR 26-12-10-771 excepts: only daytona, by
// name, and no other driver, archil included. Its two exceptions go
// together and are both read here, so the name is written once:
//
//   - §1: taken at its provider's edge without two of ADR 26-11-16-619 §1's
//     guarantees when the capability rule refuses it: a machine that holds
//     nothing of the account (it is BareNever: its guest holds
//     DAYTONA_SANDBOX_ID and Daytona's daemon), and no resolver answering
//     its guest (its resolver answers allowed names, so it has no
//     close-dns). PoolFencing.
//   - §2: its edge drops a request's Authorization, so a client through it
//     carries the value in edgeauth.Header too. CarriesAuthorization.
//
// A driver joins only by an ADR superseding 771.
var daytonaEdge = map[string]bool{"daytona": true}

// CarriesAuthorization is whether a client sending through the named
// driver's edge also sends a request's Authorization in edgeauth.Header,
// since that edge drops it (ADR 26-12-10-771 §2): daytona's alone.
func CarriesAuthorization(driver string) bool { return daytonaEdge[driver] }

// PoolFencing is how a driver whose capabilities are caps fences a pool's
// sandboxes, or why it carries no pool: what it lacks for each way. A driver
// that does both is taken on its networks. A held driver's way, a sandbox
// with no network device and the server's peer forward (963 §5), is not
// asked here: no pool reaches one yet. The capability rule decides first; a
// driver ADR 26-12-10-771 excepts is taken with DNS open only where it
// refuses, so the exception never weakens a fence the capabilities give.
func PoolFencing(driver string, caps machine.Capabilities) (Fence, error) {
	fence, err := capabilityFencing(driver, caps)
	if err != nil && daytonaEdge[driver] && !caps.Networks && slices.Contains(caps.Egress, machine.EgressAllow) && caps.URLs.Credential {
		// DNS stays open only while the driver cannot close it: one that
		// gains close-dns before a Bare guest is held to it.
		return Fence{Way: FencedAtEdge, CloseDNS: slices.Contains(caps.Egress, machine.EgressCloseDNS)}, nil
	}
	return fence, err
}

// capabilityFencing is PoolFencing's rule from what disco-vm reports alone.
func capabilityFencing(driver string, caps machine.Capabilities) (Fence, error) {
	// Every way strips the account from the machine, and fences its egress
	// to a list: the host its hop is reached at.
	var both []error
	if !caps.Bare.Strips() {
		both = append(both, errors.New("cannot make a sandbox's machine hold nothing of its provider's account"))
	}
	if !slices.Contains(caps.Egress, machine.EgressAllow) {
		both = append(both, errors.New("cannot fence a sandbox's machine's egress to its pool"))
	}
	if len(both) == 0 && caps.Networks {
		return Fence{Way: FencedOnNetwork}, nil
	}
	var edge []error
	if !slices.Contains(caps.Egress, machine.EgressCloseDNS) {
		edge = append(edge, errors.New("no resolver closed to its guest"))
	}
	if !caps.URLs.Credential {
		edge = append(edge, errors.New("no URL that answers only a credential its provider checks"))
	}
	if len(both) == 0 && len(edge) == 0 {
		return Fence{Way: FencedAtEdge, CloseDNS: true}, nil
	}
	missing := both
	if len(both) == 0 {
		// Only the way-specific lacks remain: one for each way.
		missing = []error{
			errors.New("cannot place a sandbox's machine on a network of its pool's"),
			fmt.Errorf("cannot fence one at its provider's edge: %w", errors.Join(edge...)),
		}
	}
	return Fence{}, fmt.Errorf("the %s driver cannot carry a machine pool: %w", driver, errors.Join(missing...))
}

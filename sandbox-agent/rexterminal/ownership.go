package rexterminal

import (
	"encoding/json"

	"github.com/discobox-ai/discobox/pkg/rexproto"
)

// A claim influences shared PTY sizing. The control plane separately grants
// access to the block and the underlying terminal.
type claim struct {
	order uint64
	take  bool
}

func (s *Service) claim(client, mode string) (any, *rexproto.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch mode {
	case "release":
		s.releaseClaimLocked(client)
	case "request", "take":
		if s.streams[client] == nil {
			return nil, unavailable()
		}
		s.claimOrder++
		s.claims[client] = claim{s.claimOrder, mode == "take"}
		if s.owner == "" || mode == "take" {
			s.owner = client
		}
	default:
		return nil, rexproto.InvalidArguments()
	}
	return fields{"owner": ownerValue(s.owner)}, nil
}

func ownerValue(owner string) any {
	if owner == "" {
		return nil
	}
	return owner
}

func (s *Service) releaseClaimLocked(client string) {
	delete(s.claims, client)
	if s.owner != client {
		return
	}
	var best claim
	s.owner = ""
	for next, candidate := range s.claims {
		if s.owner == "" || (candidate.take && !best.take) ||
			(candidate.take == best.take && candidate.order > best.order) {
			s.owner = next
			best = candidate
		}
	}
}

func (s *Service) resizeOwner() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ownerValue(s.owner)
}

func (s *Service) claimCall(client string, raw json.RawMessage) (any, *rexproto.Error) {
	var args struct{ Mode string }
	if json.Unmarshal(raw, &args) != nil {
		return nil, rexproto.InvalidArguments()
	}
	// Release may promote a waiting viewer. Its next resize will become the
	// shared PTY size, which the shim reports to all viewers in output order.
	return s.claim(client, args.Mode)
}

func (s *Service) ownsResize(client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner == "" || s.owner == client
}

func (s *Service) releaseStream(client string, stream *stream) {
	s.mu.Lock()
	if s.streams[client] != stream {
		s.mu.Unlock()
		return
	}
	delete(s.streams, client)
	s.releaseClaimLocked(client)
	s.mu.Unlock()
}

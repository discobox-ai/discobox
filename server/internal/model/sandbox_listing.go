package model

import (
	"encoding/json"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
)

// The stream also serves older clients with a 1 MiB SSE line buffer. Bound
// each free-form provenance field well below that, including JSON escaping.
const maxListingProvenanceBytes = 128 << 10

// ListingProvenance returns the source and origin for a listing or persisted
// listing snapshot. Raw sources stay on the sandbox for materialization.
func (s *Sandbox) ListingProvenance() (source *GitSource, origin *Origin, originKey *string) {
	if s.Source != nil {
		listed := *s.Source
		listed.URL = listingGitURL(listed.URL)
		listed.UpstreamURL = listingGitURL(listed.UpstreamURL)
		source = boundedListingProvenance(&listed)
	}
	return source, boundedListingProvenance(s.Origin), boundedListingProvenance(s.OriginKey)
}

// ListedDescription caps legacy and imported descriptions at the same byte
// length as descriptions set through the sandbox's meta API.
func (s *Sandbox) ListedDescription() string {
	if s.Description == nil {
		return ""
	}
	description := *s.Description
	if len(description) <= sandboxmeta.MaxDescriptionLength {
		return description
	}
	end := sandboxmeta.MaxDescriptionLength
	for end > 0 && !utf8.RuneStart(description[end]) {
		end--
	}
	return description[:end]
}

func boundedListingProvenance[T any](value *T) *T {
	if value == nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > maxListingProvenanceBytes {
		return nil
	}
	return value
}

func listingGitURL(value *string) *string {
	if value == nil || !strings.Contains(*value, "://") {
		// Git also accepts SCP-style SSH remotes with an optional username.
		return value
	}
	parsed, err := url.Parse(*value)
	if err != nil {
		return nil
	}
	if parsed.User == nil {
		return value
	}
	if parsed.Scheme == "ssh" || parsed.Scheme == "git+ssh" || parsed.Scheme == "ssh+git" {
		parsed.User = url.User(parsed.User.Username())
	} else {
		// An HTTP token may be in either part of the userinfo.
		parsed.User = nil
	}
	stripped := parsed.String()
	return &stripped
}

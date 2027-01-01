package assets

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// pin is a bundle in a pool's scope: the reference it is named by, the
// manifest digest it is pinned to, and whether the release names it, which is
// what lets the server's own registry credentials pull it.
type pin struct {
	ref     string
	digest  string
	release bool
	// person is whether a person named the reference, which limits where it
	// is fetched from.
	person bool
}

func (p pin) name() string { return model.BundleName(p.ref) }

// version is the tag p is named by, such as a release's v0.19.7 or a
// development build's dev-<digest>. It is "" for a reference with no tag, and
// for latest and local, which name whatever was built last.
func (p pin) version() string {
	ref, err := imagecache.ParseReference(p.ref)
	if err != nil || ref.Tag == "latest" || ref.Tag == "local" {
		return ""
	}
	return ref.Tag
}

// scope is every bundle a pool is answered: the platform and agent bundles
// the release pins, each bundle a harness config of the pool's project is
// pinned to, and each a sandbox of it is (ADR 26-10-16-423 §§7, 13, ADR
// 26-10-24-953 §2) — a sandbox keeps its pins after its config and the
// release have moved on.
//
// releaseErr says why a release bundle is missing from it, when one is, so
// that a read nothing else in scope answers fails as the server's fault
// rather than as one out of scope.
func (s *Service) scope(ctx context.Context, poolID string) (pins []pin, releaseErr error, err error) {
	projectID, err := s.authorize(ctx, poolID)
	if err != nil {
		return nil, nil, err
	}
	for _, bundle := range s.releaseBundles() {
		digests, err := bundle.pins(ctx, false)
		if err != nil {
			releaseErr = errors.Join(releaseErr, err)
		}
		for _, digest := range digests {
			pins = append(pins, pin{ref: bundle.ref, digest: digest, release: true})
		}
	}
	harnesses, named, err := s.harnessPins(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	pins = append(pins, harnesses...)
	sandboxes, err := s.store.ListSandboxBundles(ctx, projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("list sandbox bundles: %w", err)
	}
	for _, sb := range sandboxes {
		for _, bundle := range append(sb.BundlePins(), sb.AgentPin()) {
			p := pin{ref: bundle.Reference, digest: bundle.Digest}
			p.ref = strings.TrimSpace(p.ref)
			if p.ref == "" || !imagecache.IsDigest(p.digest) || slices.ContainsFunc(pins, func(other pin) bool { return other.ref == p.ref && other.digest == p.digest }) {
				continue
			}
			p.release = s.release[p.ref]
			// A sandbox keeps its pin after its harness config moves off it, and
			// then only its creator says whose word the reference is.
			personNamed, configured := named[p.ref]
			p.person = !p.release && (personNamed || (!configured && model.IsPersonID(sb.CreatedByUserID)))
			pins = append(pins, p)
		}
	}
	return pins, releaseErr, nil
}

// harnessPins is the bundle each harness config of a project is pinned to. A
// pin whose digest is no content digest — a build-mode development image,
// which is its own reference until a pool's daemon builds it — has no content
// here, and is left out. named is each reference a config of the project has,
// and whether a person named it.
func (s *Service) harnessPins(ctx context.Context, projectID string) (pins []pin, named map[string]bool, err error) {
	configs, err := s.store.ListHarnessConfigs(ctx, projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("list harness configs: %w", err)
	}
	named = map[string]bool{}
	for _, config := range configs {
		ref := strings.TrimSpace(config.Bundle)
		if ref == "" {
			continue
		}
		named[ref] = named[ref] || config.PersonSet
		if !imagecache.IsDigest(config.BundleDigest) {
			continue
		}
		pins = append(pins, pin{ref: ref, digest: config.BundleDigest, release: s.release[ref], person: !s.release[ref] && config.PersonSet})
	}
	return pins, named, nil
}

// manifest reads digest, a manifest of p, fetching it into the store when it
// is not there. A manifest whose bytes on disk are not its digest's is given
// up and fetched again, once, as a damaged blob is (damagedBlob): it is what
// every read of the pin starts from, so one left in place would fail them all.
func (s *Service) manifest(ctx context.Context, p pin, digest string) (imagecache.Manifest, error) {
	if cached, ok := s.manifests.Load(digest); ok {
		if read, ok := cached.(imagecache.Manifest); ok {
			return read, nil
		}
	}
	data, err := s.readManifest(ctx, p, digest)
	if errors.Is(err, imagecache.ErrDamaged) {
		if removeErr := s.blobs.RemoveBlob(digest); removeErr != nil {
			return imagecache.Manifest{}, errors.Join(err, removeErr)
		}
		data, err = s.readManifest(ctx, p, digest)
	}
	if err != nil {
		return imagecache.Manifest{}, err
	}
	read, err := imagecache.ParseManifest(data)
	if err != nil {
		return imagecache.Manifest{}, fmt.Errorf("%s: %w", digest, err)
	}
	s.manifests.Store(digest, read)
	return read, nil
}

func (s *Service) readManifest(ctx context.Context, p pin, digest string) ([]byte, error) {
	if err := s.ensure(ctx, p, digest, true); err != nil {
		return nil, err
	}
	return s.blobs.ReadManifestBlob(digest)
}

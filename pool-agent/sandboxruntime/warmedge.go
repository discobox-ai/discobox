package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
)

// WarmEdge is how a pool behind an edge that answers only a credential
// (archil) gives each warm build a listener credential of its own, which it
// revokes before the image is published (ADR 26-11-23-564 §7): the warm
// script runs repository code as root, and the pool's sandboxes' shared
// credential would outlive the build in whatever it copied. The driver mints
// a credential with each URL it gives for a machine's service, and revokes
// one alone by its handle (disco-vm engine.URL, engine.RevokeCredential).
type WarmEdge struct {
	// Engine is the pool's driver opened in the disco-vm pool of the pool's
	// own machine, asked only to mint and revoke.
	Engine *engine.Engine
	// Host is the pool's own machine's name in Engine's pool, whose pool URL
	// is the listener every sandbox, and the build, reaches.
	Host string
	// Address is the address a sandbox dials in place of the edge's name,
	// as the pool resolves it for its sandboxes. Empty, the pool's host has
	// not resolved yet, and a build is refused before anything is minted or
	// made: its bridges would have to resolve the name inside the fence
	// (ADR 26-11-16-619 §3), as a plan build's are refused.
	Address func() string
}

func (r *MachineSandboxRuntime) warmEdgePath(id string) string {
	return filepath.Join(r.root.PoolData(r.projectID, r.poolID), "warm-edge", id+".json")
}

// issueWarmEdge delivers only the credential minted for this build. Save the
// handle before the token can leave the pool, so a crash cannot strand a
// credential that a guest received.
func (r *MachineSandboxRuntime) issueWarmEdge(ctx context.Context, id string) (*sandboxconfig.RuntimeEdge, error) {
	if r.poolEdge == nil {
		return nil, nil
	}
	if r.warmEdge == nil {
		return nil, errors.New("the pool has not received its build edge configuration")
	}
	var address string
	if r.warmEdge.Address != nil {
		address = r.warmEdge.Address()
	}
	if address == "" {
		return nil, errors.New("the pool's host has not resolved yet, so the build could not reach the pool through its edge")
	}
	host, err := r.warmEdge.Engine.Get(ctx, r.warmEdge.Host)
	if err != nil {
		return nil, fmt.Errorf("find the pool's own machine for the warm build's listener credential: %w", err)
	}
	reach, err := r.warmEdge.Engine.URL(ctx, host, machine.URLPool)
	if err != nil {
		return nil, fmt.Errorf("issue the warm build's listener credential: %w", err)
	}
	c := reach.Credential
	if c == nil || c.ID == "" {
		return nil, errors.New("the driver returned no revocable warm build credential")
	}
	if err := writeWarmJSON(r.warmEdgePath(id), c.ID); err != nil {
		retire, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		return nil, errors.Join(err, r.warmEdge.Engine.RevokeCredential(retire, c.ID))
	}
	endpoint, err := url.Parse(reach.URL)
	proxyEndpoint, proxyErr := url.Parse(r.poolEndpoints.Proxy)
	if err != nil || proxyErr != nil || endpoint.Scheme != "https" || endpoint.Host != proxyEndpoint.Host {
		return nil, errors.New("the driver returned a warm-build edge that does not match the pool listener")
	}
	if err := sandboxconfig.ValidateEdgeCredential(c.Header, c.Token); err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok || c.Expires.Before(deadline) {
		return nil, errors.New("the warm-build edge credential expires before the build deadline")
	}
	return &sandboxconfig.RuntimeEdge{Address: address, Header: c.Header, Token: c.Token, Expires: c.Expires}, nil
}

func (r *MachineSandboxRuntime) revokeWarmEdge(ctx context.Context, id string) error {
	path := r.warmEdgePath(id)
	handle, err := readWarmJSON[string](path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.warmEdge == nil {
		return errors.New("the pool has no driver for revoking the warm-build edge credential")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := r.warmEdge.Engine.RevokeCredential(ctx, handle); err != nil {
		return fmt.Errorf("revoke the warm build's listener credential: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// sweepWarmEdges runs under the imaging lock. No running build can own any
// of these handles when an imaging sweep holds that lock.
func (r *MachineSandboxRuntime) sweepWarmEdges(ctx context.Context) error {
	entries, err := os.ReadDir(filepath.Dir(r.warmEdgePath("")))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		id := name[:len(name)-len(filepath.Ext(name))]
		if !entry.IsDir() && filepath.Ext(name) == ".json" && layout.IsWarmBuildID(id) {
			errs = append(errs, r.revokeWarmEdge(ctx, id))
		}
	}
	return errors.Join(errs...)
}

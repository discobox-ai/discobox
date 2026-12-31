package upgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	// poolLimit bounds the wait for a new pool, which downloads its image.
	poolLimit = 6 * time.Minute
	// poolReady is what poolState says of a pool that can take boxes.
	poolReady = "state=active health=ready ready=true schedulable=true"
)

// pool is one of the run's pools.
type pool struct {
	n  int
	id string
	// container is the pool's container as it was before the upgrade.
	container string
	// usable says that the pool was ready when it was last checked.
	usable bool
}

var poolsCheck = check{
	setupName:  "A Docker pool of the old server becomes active and ready",
	verifyName: "A pool made before the upgrade is ready in a new container that runs the new release",
	about:      "pool",
	setup: func(b *box) error {
		first, provider, err := defaultPool()
		if err != nil {
			return err
		}
		b.pool.id = first.ID
		if b.pool.n > 1 {
			if b.pool.id, err = createPool(fmt.Sprintf("upgrade-%d", b.pool.n), provider, first.Proxy); err != nil {
				return err
			}
		}
		return b.pool.waitReady(poolLimit)
	},
	verify: func(b *box) error {
		err := b.pool.waitReady(waitLimit)
		b.pool.usable = err == nil
		if err != nil {
			return err
		}
		now, err := b.pool.find()
		if err != nil {
			return err
		}
		var problems []error
		if now.ID == b.pool.container {
			problems = append(problems, fmt.Errorf("the pool's container = %s, the one from before the upgrade, want a new one", now.ID))
		}
		if want := suite.server.release.manifest.Images.SandboxBase; now.Config.Image != want {
			problems = append(problems, fmt.Errorf("the pool's container runs %q, want %q", now.Config.Image, want))
		}
		return errors.Join(problems...)
	},
}

// listedPool is a pool as `discobox admin pool ls` and `get` print it.
type listedPool struct {
	ID, ProviderInstanceID string
	State, Health          string
	Ready, Schedulable     bool
	// Proxy is how the pool reaches the internet, when it is not directly.
	Proxy json.RawMessage
}

// defaultPool waits for the pool that a new server makes by itself, and returns
// it with its provider, which must be Docker.
func defaultPool() (listedPool, string, error) {
	var listed struct{ Pools []listedPool }
	var project struct{ DefaultPoolID string }
	if err := poll(waitLimit, "the default pool", "there", func() (string, error) {
		if err := getJSON(&project, "admin", "project", "get", "default"); err != nil {
			return "", err
		}
		if project.DefaultPoolID == "" {
			return "missing", nil
		}
		return "there", getJSON(&listed, "admin", "pool", "ls")
	}); err != nil {
		return listedPool{}, "", err
	}
	for _, p := range listed.Pools {
		if p.ID != project.DefaultPoolID {
			continue
		}
		var provider struct{ Type string }
		if err := getJSON(&provider, "admin", "provider", "get", p.ProviderInstanceID); err != nil {
			return p, "", err
		}
		if provider.Type != "docker" {
			return p, "", fmt.Errorf("the default pool's provider is %q, want \"docker\": this test needs a host whose default pool is a Docker one", provider.Type)
		}
		return p, p.ProviderInstanceID, nil
	}
	return listedPool{}, "", fmt.Errorf("`discobox admin pool ls` does not list the default pool %s", project.DefaultPoolID)
}

// createPool makes a second pool and returns its ID. The CLI can't give a pool
// a proxy. Inside a discobox a pool has no internet access without the one that
// the server gives its default pool, so there the pool is made through the API.
func createPool(name, provider string, proxy json.RawMessage) (string, error) {
	if len(proxy) == 0 {
		return create("admin", "pool", "create", name, "--provider", provider)
	}
	body, err := json.Marshal(map[string]any{"name": name, "providerInstanceId": provider, "proxy": proxy})
	if err != nil {
		return "", err
	}
	// Releases before v0.21.0 serve the API without the /api prefix.
	status, answer, err := post("/api/projects/default/pools", body)
	if err == nil && status == http.StatusNotFound {
		status, answer, err = post("/projects/default/pools", body)
	}
	if err != nil {
		return "", err
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return "", fmt.Errorf("making the pool %s through the API answered %d: %s", name, status, answer)
	}
	return madeID(string(answer))
}

func post(path string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, suite.server.url+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // Read to its end below.
	answer, err := io.ReadAll(resp.Body)
	return resp.StatusCode, answer, err
}

// waitReady waits until the pool can take boxes.
func (p *pool) waitReady(limit time.Duration) error {
	return poll(limit, "the pool "+p.id, poolReady, func() (string, error) {
		var now listedPool
		err := getJSON(&now, "admin", "pool", "get", p.id)
		return fmt.Sprintf("state=%s health=%s ready=%t schedulable=%t", now.State, now.Health, now.Ready, now.Schedulable), err
	})
}

// find is the pool's container as it is now.
func (p *pool) find() (container, error) {
	return findContainer("name=^/discobox-vm-" + p.id + "$")
}

package poolruntime

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pool-agent/bundle"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
)

// What apply applies is placed with the bootstrap: each blob of the pool's
// bundles in the box's content store, by digest, so the box fetches nothing
// (ADR 26-10-30-875 §5).
func TestApplyTreePlacesEveryBlobOfThePoolsBundles(t *testing.T) {
	manifest, layer := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	blobs := map[string]string{manifest: "manifest", layer: "layer"}
	box := sandbox.PoolBox{
		Blobs: []string{manifest, layer},
		OpenBlob: func(_ context.Context, digest string) (io.ReadCloser, int64, error) {
			return io.NopCloser(strings.NewReader(blobs[digest])), int64(len(blobs[digest])), nil
		},
	}
	tree := applyTree(context.Background(), []BoxFile{{Path: "/etc/discobox/pool-agent/bootstrap.json", Data: []byte("{}")}}, box)
	defer tree.Close()
	got := map[string]string{}
	tr := tar.NewReader(tree)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		got["/"+strings.TrimSuffix(header.Name, "/")] = string(data)
	}
	for path, want := range map[string]string{
		"/etc/discobox/pool-agent/bootstrap.json": "{}",
		agentlayer.PlacedDir:                      "",
		agentlayer.PlacedBlob(manifest):           "manifest",
		agentlayer.PlacedBlob(layer):              "layer",
	} {
		if data, ok := got[path]; !ok || data != want {
			t.Fatalf("tree = %q; want %s holding %q", got, path, want)
		}
	}
}

func TestApplyTreeFailsOnABlobItCannotRead(t *testing.T) {
	box := sandbox.PoolBox{
		Blobs: []string{"sha256:" + strings.Repeat("1", 64)},
		OpenBlob: func(context.Context, string) (io.ReadCloser, int64, error) {
			return nil, 0, errors.New("the registry is down")
		},
	}
	tree := applyTree(context.Background(), nil, box)
	defer tree.Close()
	if _, err := io.Copy(io.Discard, tree); err == nil || !strings.Contains(err.Error(), "the registry is down") {
		t.Fatalf("read the tree: %v; want the blob's error", err)
	}
}

// The pool bundle's version is placed beside the bootstrap, and as an empty
// file when it is unknown, so none is left from the bundle before. A version
// that moved alone leaves the box current: it restarts no pool.
func TestABoxIsPlacedWithItsBundlesVersion(t *testing.T) {
	placement := BoxPlacement{Box: sandbox.PoolBox{Bundles: []sandbox.BundlePin{{Name: "pool", Digest: "sha256:1"}}}}
	record, err := RecordOf(placement)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"", "v0.19.7"} {
		placement.Box.Version = want
		files, err := bootstrapFiles(placement)
		if err != nil {
			t.Fatal(err)
		}
		at := slices.IndexFunc(files, func(file BoxFile) bool { return file.Path == bundle.VersionFile })
		if at < 0 || string(files[at].Data) != want {
			t.Errorf("files = %+v, want %s holding %q", files, bundle.VersionFile, want)
		}
		if current, err := record.Current(placement); err != nil || !current {
			t.Errorf("at version %q the box is current = %v, %v", want, current, err)
		}
	}
}

package harness_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/featuretest"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// Each harness bundle carries its harness as a feature (ADR 26-10-16-423
// §§2, 4): its directory is the feature, and its Dockerfile's bundle stage
// copies the files the feature names into /features/<name>/. The feature must
// load, require only what the platform provides, and have everything it names
// copied, or the first box to apply the bundle is the first thing to say so.
func TestEveryHarnessFeatureLoadsAndIsCopiedWhole(t *testing.T) {
	platform, err := os.ReadDir("../sandbox-agent/features")
	if err != nil {
		t.Fatal(err)
	}
	var provided []string
	for _, entry := range platform {
		if entry.IsDir() {
			provided = append(provided, entry.Name())
		}
	}
	specs, err := filepath.Glob(filepath.Join("*", provisionspec.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) == 0 {
		t.Fatal("no harness declares a feature")
	}
	for _, spec := range specs {
		dir := filepath.Dir(spec)
		t.Run(dir, func(t *testing.T) {
			feature := featuretest.Load(t, dir)
			for _, name := range feature.Spec.Requires {
				if !slices.Contains(provided, name) {
					t.Errorf("requires %q, which the platform does not provide", name)
				}
			}
			dockerfile, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			tree := "/" + provisionspec.FeaturesDir + "/" + feature.Name
			copied := copiedInto(string(dockerfile), tree)
			files := []string{provisionspec.FileName}
			for _, step := range feature.Spec.Steps {
				files = append(files, step.Files()...)
			}
			for _, file := range files {
				if !slices.ContainsFunc(copied, func(c string) bool { return file == c || strings.HasPrefix(file, c+"/") }) {
					t.Errorf("the Dockerfile copies no %s into %s", file, tree)
				}
			}
		})
	}
}

// Every harness installs its own restart declaration, with a check, because
// the file is at one path for the whole box and a switch of harness removes
// nothing the last harness installed. A harness without the step would inherit
// the last one's.
func TestEveryHarnessInstallsItsOwnRestartDeclaration(t *testing.T) {
	specs, err := filepath.Glob(filepath.Join("*", provisionspec.FileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range specs {
		dir := filepath.Dir(spec)
		t.Run(dir, func(t *testing.T) {
			feature := featuretest.Load(t, dir)
			var found bool
			for _, step := range feature.Spec.Steps {
				if step.File == nil || step.File.Path != "/usr/local/libexec/discobox/harness-restart.json" {
					continue
				}
				found = true
				if step.Check == "" {
					t.Errorf("step %q installs the declaration with no check, so a switch back is not put right", step.Name)
				}
			}
			if !found {
				t.Error("installs no /usr/local/libexec/discobox/harness-restart.json: after a switch it would keep the last harness's declaration")
			}
		})
	}
}

// copiedInto is each path, relative to tree, that a COPY in dockerfile puts
// there from the build context.
func copiedInto(dockerfile, tree string) []string {
	var copied []string
	for line := range strings.SplitSeq(dockerfile, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "COPY" {
			continue
		}
		var args []string
		for _, field := range fields[1:] {
			if !strings.HasPrefix(field, "--") {
				args = append(args, field)
			}
		}
		dest := args[len(args)-1]
		switch {
		case strings.HasSuffix(dest, "/") && strings.TrimSuffix(dest, "/") == tree:
			for _, source := range args[:len(args)-1] {
				copied = append(copied, filepath.Base(source))
			}
		case strings.HasPrefix(dest, tree+"/"):
			relative := strings.TrimSuffix(strings.TrimPrefix(dest, tree+"/"), "/")
			if strings.HasSuffix(dest, "/") {
				for _, source := range args[:len(args)-1] {
					copied = append(copied, relative+"/"+filepath.Base(source))
				}
			} else {
				copied = append(copied, relative)
			}
		}
	}
	return copied
}

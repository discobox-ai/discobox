package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/devimage"
)

func TestGoModuleFilesReportsDependencyError(t *testing.T) {
	t.Setenv("GOWORK", "off")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := goModuleFiles(context.Background(), root, root, "./missing")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("want wrapped exit error, got %v", err)
	}
	if !strings.Contains(err.Error(), "go list deps in "+root) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("dependency error lost its directory or stderr: %v", err)
	}
}

func loadDockerImageSpecs(t *testing.T) ([]imageSpec, string) {
	t.Helper()
	// findRepoRoot rather than a count of "..": the command has moved down the
	// tree once already, and a hardcoded depth fails the whole package the next
	// time it does.
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	specs, err := dockerImageSpecs(context.Background(), repoRoot, "discobox")
	if err != nil {
		t.Fatal(err)
	}
	return specs, repoRoot
}

func TestDockerImageSpecsBuildAllDevImagesAndUpdateEnv(t *testing.T) {
	specs, _ := loadDockerImageSpecs(t)
	if len(specs) != 11 {
		t.Fatalf("image specs = %d, want base, the pool-agent bundle, the agent, platform, and seven harnesses' bundles", len(specs))
	}

	gotNames := make([]string, 0, len(specs))
	gotEnvKeys := map[string]bool{}
	for _, spec := range specs {
		if spec.bundle && !strings.Contains(strings.Join(spec.buildArgs, " "), "--builder discobox ") {
			t.Errorf("%s does not select the OCI bundle builder: %v", spec.name, spec.buildArgs)
		}
		if !spec.bundle && contains(spec.buildArgs, "--builder") {
			t.Errorf("%s overrides the runnable-image builder: %v", spec.name, spec.buildArgs)
		}
		gotNames = append(gotNames, spec.name)
		if spec.envImageKey == "" {
			t.Fatalf("%s does not update an image reference in .env", spec.name)
		}
		gotEnvKeys[spec.envImageKey] = true
	}
	// No harness is a runnable image (issue #270): a harness is its bundle
	// alone, and the sandbox agent ships only as the agent bundle (ADR
	// 26-10-24-953 §2).
	wantNames := []string{baseSpecName, poolAgentBundleSpecName, agentSpecName, "platform"}
	// The harnesses in the inventory's order (harness/builtin.go).
	for _, name := range []string{"claude-code", "codex", "opencode", "copilot", "omp", "pi", "shell"} {
		wantNames = append(wantNames, "harness-"+name)
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("image build order = %#v, want %#v", gotNames, wantNames)
	}
	for _, key := range []string{
		"DISCOBOX_PLATFORM_BUNDLE",
		"DISCOBOX_AGENT_BUNDLE",
		"DISCOBOX_POOL_AGENT_BUNDLE",
		"DISCOBOX_HARNESS_CODEX_BUNDLE",
		"DISCOBOX_HARNESS_CLAUDE_CODE_BUNDLE",
		"DISCOBOX_HARNESS_OPENCODE_BUNDLE",
		"DISCOBOX_HARNESS_COPILOT_BUNDLE",
		"DISCOBOX_HARNESS_OMP_BUNDLE",
		"DISCOBOX_HARNESS_PI_BUNDLE",
		"DISCOBOX_HARNESS_SHELL_BUNDLE",
	} {
		if !gotEnvKeys[key] {
			t.Errorf("watcher does not update %s", key)
		}
	}
	for key := range gotEnvKeys {
		if strings.HasPrefix(key, "DISCOBOX_DEFAULT_SANDBOX_IMAGE") ||
			(strings.HasPrefix(key, "DISCOBOX_HARNESS_") && strings.HasSuffix(key, "_IMAGE")) {
			t.Errorf("watcher still writes the runnable-image key %s", key)
		}
	}
	// The pool-agent image is retired: a Docker pool's container runs the
	// sandbox base image, provisioned from bundles (ADR 26-10-24-953 §2).
	for _, key := range []string{"DISCOBOX_DOCKER_POOL_IMAGE", "DISCOBOX_DOCKER_POOL_IMAGE_DIGEST"} {
		if gotEnvKeys[key] {
			t.Errorf("watcher still writes the retired pool-agent image key %s", key)
		}
	}
}

// The agent bundle is exported as a layout from the sandbox agent
// Dockerfile's agent stage, FROM scratch: the agent's build is its input, and
// no feature is (ADR 26-10-24-953 §2), so an edit to one rebuilds the platform
// alone.
func TestDockerImageSpecsExportTheAgentBundle(t *testing.T) {
	specs, repoRoot := loadDockerImageSpecs(t)
	bundle, ok := specNamed(specs, agentSpecName)
	if !ok {
		t.Fatal("missing the agent bundle's watcher")
	}
	args := strings.Join(bundle.buildArgs, " ")
	layoutDir := filepath.Join(repoRoot, "build", "assets", "discobox-agent")
	if !bundle.bundle || bundle.layoutDir != layoutDir || !strings.Contains(args, "-f sandbox-agent/Dockerfile --target agent") || bundle.envImageKey != agentBundleEnvKey {
		t.Fatalf("agent bundle watcher does not export the agent stage into %s: %#v", layoutDir, bundle)
	}
	if !contains(bundle.files, filepath.Join(repoRoot, "sandbox-agent", "cmd", "discobox-sandbox-agent", "main.go")) {
		t.Fatal("the agent bundle does not watch the agent's source")
	}
	for _, file := range bundle.files {
		if strings.Contains(file, string(filepath.Separator)+"features"+string(filepath.Separator)) {
			t.Fatalf("the agent bundle watches a feature's file: %s", file)
		}
	}
}

// The pool-agent bundle is exported as a layout from pool-agent/Dockerfile's
// bundle stage, and is FROM scratch: the agent's build and its units are its
// inputs, and the shared base is not (ADR 26-10-23-551 §2).
func TestDockerImageSpecsExportThePoolAgentBundle(t *testing.T) {
	specs, repoRoot := loadDockerImageSpecs(t)
	bundle, ok := specNamed(specs, poolAgentBundleSpecName)
	if !ok {
		t.Fatal("missing the pool-agent bundle's watcher")
	}
	args := strings.Join(bundle.buildArgs, " ")
	layoutDir := filepath.Join(repoRoot, "build", "assets", "discobox-pool-agent-bundle")
	if !bundle.bundle || bundle.layoutDir != layoutDir || !strings.Contains(args, "-f pool-agent/Dockerfile --target bundle") ||
		!strings.Contains(args, "--output type=oci,dest="+partialLayout(layoutDir)) || contains(bundle.buildArgs, "-t") {
		t.Fatalf("pool-agent bundle watcher does not export the bundle stage into %s: %#v", layoutDir, bundle)
	}
	for _, want := range []string{
		filepath.Join(repoRoot, "pool-agent", "Dockerfile"),
		filepath.Join(repoRoot, "pool-agent", "bundle", "features", "pool-agent", "systemd", "discobox-pool-agent@.service"),
		filepath.Join(repoRoot, "pool-agent", "bundle", "features", "pool-builder", "provision.yaml"),
		filepath.Join(repoRoot, "pool-agent", "cmd", "discobox-pool-agent", "main.go"),
	} {
		if !contains(bundle.files, want) {
			t.Errorf("pool-agent bundle does not watch %s", want)
		}
	}
	if base := filepath.Join(repoRoot, "server", "providers", "dockerworker", "sandbox-image", "Dockerfile"); contains(bundle.files, base) {
		t.Errorf("pool-agent bundle watches the shared base %s, which it is not built on", base)
	}
}

func TestDockerImageSpecsIncludeIndependentlyWatchedHarnesses(t *testing.T) {
	specs, repoRoot := loadDockerImageSpecs(t)
	sandboxDockerfile := filepath.Join(repoRoot, "sandbox-agent", "Dockerfile")
	for _, name := range []string{"codex", "claude-code", "shell"} {
		stageDir := filepath.Join(repoRoot, "build", "harness-bundles", harnessDir(name))
		target := "bundle"
		if name == "shell" {
			target = "label"
		}
		bundle, ok := specNamed(specs, "harness-"+name)
		if !ok {
			t.Fatalf("missing bundle watcher for %s", name)
		}
		args := strings.Join(bundle.buildArgs, " ")
		if !strings.Contains(args, "-f "+filepath.Join(stageDir, "Dockerfile")) || !strings.Contains(args, "--target "+target) ||
			bundle.buildArgs[len(bundle.buildArgs)-1] != stageDir || bundle.contextDir != stageDir || bundle.stage == nil {
			t.Fatalf("bundle watcher for %s does not build its staged context's %s stage: %#v", name, target, bundle)
		}
		// Exported as a layout, never into an image store.
		layoutDir := filepath.Join(repoRoot, "build", "assets", "discobox-harness-"+name)
		if bundle.layoutDir != layoutDir || !strings.HasPrefix(args, "buildx build ") ||
			!strings.Contains(args, "--output type=oci,dest="+partialLayout(layoutDir)) || contains(bundle.buildArgs, "-t") {
			t.Fatalf("bundle watcher for %s does not export its bundle into %s: %#v", name, layoutDir, bundle)
		}
		// FROM scratch: nothing of the sandbox agent is an input of the bundle.
		if contains(bundle.files, sandboxDockerfile) || strings.Contains(args, "SANDBOX_AGENT_IMAGE") {
			t.Fatalf("%s bundle is built on the sandbox agent image: %#v", name, bundle)
		}
		if !bundle.bundle {
			t.Fatalf("%s bundle is not marked as one, so copy-mode would copy it to pool daemons", name)
		}

		if _, ok := specNamed(specs, "harness-"+name+"-image"); ok {
			t.Fatalf("%s still has a runnable image twin; a harness is its bundle alone", name)
		}
		// Its declaration is an input; another harness's is not.
		own := filepath.Join(repoRoot, "harness", harnessDir(name), "harness.json")
		if !contains(bundle.files, own) {
			t.Fatalf("%s watcher does not watch its declaration", bundle.name)
		}
		for _, file := range bundle.files {
			if strings.HasSuffix(file, "harness.json") && file != own {
				t.Fatalf("%s watcher includes unrelated declaration %s", bundle.name, file)
			}
		}
	}
}

// The platform bundle is the sandbox agent Dockerfile's FROM scratch stage, so
// it is built from the sandbox agent's inputs and not the shared base.
func TestDockerImageSpecsBuildThePlatformBundleFromItsOwnStage(t *testing.T) {
	specs, repoRoot := loadDockerImageSpecs(t)
	platform, ok := specNamed(specs, platformSpecName)
	if !ok {
		t.Fatal("missing platform bundle watcher")
	}
	args := strings.Join(platform.buildArgs, " ")
	if !strings.Contains(args, "-f sandbox-agent/Dockerfile --target platform") ||
		!strings.Contains(args, "--output type=oci,dest="+partialLayout(filepath.Join(repoRoot, "build", "assets", "discobox-platform"))) ||
		platform.envImageKey != "DISCOBOX_PLATFORM_BUNDLE" || !platform.bundle {
		t.Fatalf("platform bundle spec = %#v", platform)
	}
	for _, rel := range []string{"sandbox-agent/Dockerfile", "sandbox-agent/image.json"} {
		if !contains(platform.files, filepath.Join(repoRoot, filepath.FromSlash(rel))) {
			t.Errorf("platform bundle watcher does not rebuild when %s changes", rel)
		}
	}
	if contains(platform.files, filepath.Join(repoRoot, "server", "providers", "dockerworker", "sandbox-image", "Dockerfile")) {
		t.Error("platform bundle is FROM scratch but rebuilds when the sandbox base image changes")
	}
	if _, ok := specNamed(specs, "sandbox-agent"); ok {
		t.Fatal("the sandbox agent is still built as a runnable image; it ships only as the platform bundle")
	}
}

func TestUpdateEnvUpdatesAllImageReferencesWithoutDroppingUserValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("USER_SETTING=keep\nDISCOBOX_PLATFORM_BUNDLE=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{
		"DISCOBOX_PLATFORM_BUNDLE":            "discobox-platform:dev-platform",
		"DISCOBOX_HARNESS_CODEX_BUNDLE":       "discobox-harness-codex:dev-codex",
		"DISCOBOX_HARNESS_CLAUDE_CODE_BUNDLE": "discobox-harness-claude-code:dev-claude",
		devimage.SyncEnv:                      "true",
		devimage.ManifestEnv:                  "/tmp/discobox-dev-images.json",
	}
	if err := updateEnv(path, values); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	env := string(data)
	if !strings.Contains(env, "USER_SETTING=keep\n") {
		t.Fatalf("user value was not preserved:\n%s", env)
	}
	for key, value := range values {
		if !strings.Contains(env, key+"="+value+"\n") {
			t.Errorf("%s was not updated in .env:\n%s", key, env)
		}
	}
}

func TestDevelopmentImageEnvPublishesTheCompleteManifestAfterAPartialBuild(t *testing.T) {
	specs := []imageSpec{
		{name: baseSpecName, devPrefix: "m-base:dev-", envImageKey: "BASE"},
		{name: "z-image", devPrefix: "z-image:dev-", envImageKey: "ZIMAGE"},
		{name: "platform", devPrefix: "platform:dev-", envImageKey: "PLATFORM", bundle: true},
		{name: "a-image", devPrefix: "a-image:dev-", envImageKey: "AIMAGE"},
	}
	// A bundle is not among the images a pool daemon is given, but its
	// reference is still published: the server serves it from its layout.
	platformDigest := "sha256:" + strings.Repeat("ab", 32)
	manifest, err := devimage.NewManifest([]devimage.Image{
		{Reference: "z-image:dev-new", ID: "sha256:z-new"},
		{Reference: "a-image:dev-new", ID: "sha256:a-new"},
		{Reference: "m-base:dev-new", ID: "sha256:base-new"},
	}, []devimage.Bundle{{Reference: "platform:dev-new", Digest: platformDigest, Layout: filepath.Join(t.TempDir(), "platform.tar")}})
	if err != nil {
		t.Fatal(err)
	}

	values, err := developmentImageEnv(specs, manifest, "/tmp/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"AIMAGE":         "a-image:dev-new",
		"ZIMAGE":         "z-image:dev-new",
		"PLATFORM":       "platform:dev-new",
		"BASE":           "m-base:dev-new",
		devimage.SyncEnv: "true", devimage.ManifestEnv: "/tmp/manifest.json",
	}
	if !reflect.DeepEqual(values, want) {
		t.Fatalf("environment = %#v, want complete manifest values %#v", values, want)
	}
}

func TestDevImageTag(t *testing.T) {
	got := devImageTag("discobox-sandbox-base:dev-", "sha256:0123456789abcdef0000")
	if got != "discobox-sandbox-base:dev-0123456789ab" {
		t.Fatalf("devImageTag = %q", got)
	}
}

// An image whose Dockerfile turns a metadata build argument into a manifest
// label must be built with that argument. The Dockerfiles refuse an empty one,
// so a miss is a failed build rather than a quietly empty label — but only
// once the watcher runs it, and for the platform's layer it would be every
// harness at once.
//
// Checked per build target, since one Dockerfile now builds two artifacts: a
// target needs the argument when any stage it builds labels with it.
// An argument passed to a Dockerfile that declares no such ARG is just as
// broken, and reads as working.
func TestSpecsPassImageMetadataToEveryLabeledImage(t *testing.T) {
	specs, _ := loadDockerImageSpecs(t)
	labeled := map[string]string{}
	for _, spec := range specs {
		if spec.stage != nil {
			if err := spec.stage(); err != nil {
				t.Fatal(err)
			}
		}
		data, err := os.ReadFile(filepath.Join(spec.contextDir, spec.dockerfile))
		if err != nil {
			t.Fatal(err)
		}
		dockerfile := string(data)
		built := builtStages(dockerfile, spec.target)
		if len(built) == 0 {
			t.Fatalf("%s builds target %q, which %s has no stage for", spec.name, spec.target, spec.dockerfile)
		}
		declares := strings.Contains(built, "LABEL "+harness.ImageLabel+"=") || strings.Contains(built, "LABEL "+harness.ImageLayerLabelPrefix)
		if spec.metadataArg == "" {
			if declares {
				t.Errorf("%s builds a manifest label but its spec passes no metadata to fill it", spec.name)
			}
			continue
		}
		labeled[spec.name] = spec.metadataArg
		// A runnable image labels the manifest in its own stage, not only in
		// one it builds: its digest, which a sandbox pins, has to move with
		// every edit to the manifest the server composes, and a label in a
		// stage it merely copies from never reaches its config.
		if !spec.bundle {
			own := builtStages(onlyStage(dockerfile, spec.target), "")
			if !strings.Contains(own, "LABEL "+harness.ImageLabel+"=") && !strings.Contains(own, "LABEL "+harness.ImageLayerLabelPrefix) {
				t.Errorf("%s is runnable but its %q stage labels no manifest, so its digest does not move with the manifest", spec.name, spec.target)
			}
		}
		if !strings.Contains(dockerfile, "ARG "+spec.metadataArg+"\n") {
			t.Errorf("%s is built with %s but %s declares no such ARG", spec.name, spec.metadataArg, spec.dockerfile)
		}
		if spec.metadataFile == "" {
			t.Errorf("%s passes %s but its spec has no image.json to fill it from", spec.name, spec.metadataArg)
			continue
		}
		if !contains(spec.buildArgs, spec.metadataArg+"=") {
			t.Errorf("%s has no %s= placeholder for buildImage to fill in: %#v", spec.name, spec.metadataArg, spec.buildArgs)
		}
	}
	// The platform's layer on its bundle, and every harness's own, `shell`
	// included, on its bundle.
	want := map[string]string{
		platformSpecName: harness.LayerMetadataBuildArg,
	}
	builtins, err := harness.Builtins()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range builtins {
		want["harness-"+d.ID] = harness.MetadataBuildArg
	}
	if !maps.Equal(labeled, want) {
		t.Fatalf("labeled images = %v, want %v", labeled, want)
	}
}

// onlyStage returns the named stage of dockerfile, its FROM line included, as
// a Dockerfile of its own.
func onlyStage(dockerfile, name string) string {
	var out []string
	in := false
	for _, line := range strings.Split(dockerfile, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "FROM") {
			in = len(fields) >= 4 && strings.EqualFold(fields[len(fields)-2], "AS") && fields[len(fields)-1] == name
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// builtStages returns the text of every stage building target means building
// (the last stage when target is empty): the stage itself, and every stage it
// is built FROM or copies or mounts from, transitively.
func builtStages(dockerfile, target string) string {
	type stage struct {
		name, from string
		lines      []string
	}
	var stages []*stage
	for _, line := range strings.Split(dockerfile, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "FROM") {
			current := &stage{}
			for i, field := range fields[1:] {
				if strings.HasPrefix(field, "--") {
					continue
				}
				if current.from == "" {
					current.from = field
				}
				if strings.EqualFold(field, "AS") && i+2 < len(fields) {
					current.name = fields[i+2]
				}
			}
			stages = append(stages, current)
			continue
		}
		if len(stages) > 0 {
			stages[len(stages)-1].lines = append(stages[len(stages)-1].lines, line)
		}
	}
	if len(stages) == 0 {
		return ""
	}
	byName := map[string]*stage{}
	for _, s := range stages {
		if s.name != "" {
			byName[s.name] = s
		}
	}
	start := stages[len(stages)-1]
	if target != "" {
		start = byName[target]
		if start == nil {
			return ""
		}
	}
	var out strings.Builder
	seen := map[*stage]bool{}
	var visit func(*stage)
	visit = func(s *stage) {
		if s == nil || seen[s] {
			return
		}
		seen[s] = true
		out.WriteString(strings.Join(s.lines, "\n"))
		out.WriteString("\n")
		visit(byName[s.from])
		for _, line := range s.lines {
			for _, field := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == ',' }) {
				if from, ok := strings.CutPrefix(field, "--from="); ok {
					visit(byName[from])
				} else if from, ok := strings.CutPrefix(field, "from="); ok {
					visit(byName[from])
				}
			}
		}
	}
	visit(start)
	return out.String()
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func harnessDir(name string) string {
	if name == "codex" {
		return "codex-cli"
	}
	return name
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// release:image clamps a bundle's file times as the watcher does, and a box
// fetches only the layers its store lacks, so the two must name one epoch:
// apart, a release's bundles share no layer with the dev loop's and nothing
// else would say so.
func TestReleaseImageClampsBundlesToTheWatchersEpoch(t *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	taskfile, err := os.ReadFile(filepath.Join(root, "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	want := "--build-arg SOURCE_DATE_EPOCH=" + harness.BundleSourceDateEpoch + "{{else}}"
	if !strings.Contains(string(taskfile), want) {
		t.Fatalf("Taskfile.yml's release:image does not build bundles with %q; it must match harness.BundleSourceDateEpoch", want)
	}
}

// Every local buildx build in the Taskfile takes buildx:local-builder's
// choice, and has buildx:builder prepare it, as the watcher's bundle exports
// do: a build on the docker-container
// builder where the daemon's own would do has no way out of a box. Only the
// release's emulated fallbacks, where depot is missing, build on it directly.
func TestTaskfileLocalBuildsTakeTheLocalBuilder(t *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var taskfile struct {
		Tasks map[string]yaml.Node `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(data, &taskfile); err != nil {
		t.Fatal(err)
	}
	fallbacks := map[string]bool{"release:image": true, "vm:push": true}
	local := 0
	for name, node := range taskfile.Tasks {
		body, err := yaml.Marshal(&node)
		if err != nil {
			t.Fatal(err)
		}
		task := string(body)
		if !strings.Contains(task, "docker buildx build") || fallbacks[name] {
			continue
		}
		local++
		chosen := strings.Contains(task, "sh: go tool task --silent buildx:local-builder") &&
			strings.Count(task, "--builder ") == strings.Count(task, "--builder {{.BUILDER}}")
		prepared := strings.Contains(task, "task: buildx:builder") && strings.Contains(task, "BUILDX_BUILDER: '{{.BUILDER}}'")
		if !chosen || !prepared {
			t.Errorf("Taskfile.yml's %s builds with buildx but not on buildx:local-builder's choice, prepared by buildx:builder", name)
		}
	}
	if local == 0 {
		t.Fatal("found no local buildx build in Taskfile.yml")
	}
}

// A bundle's export names the builder it was given, the host daemon's own by
// its context's name included: left unnamed, buildx would take whichever is
// selected.
func TestBundleBuildArgsNameTheirBuilder(t *testing.T) {
	for _, builder := range []string{"default", "discobox"} {
		if args := strings.Join(bundleBuildArgs(builder, "build/assets/x", "."), " "); !strings.Contains(args, "--builder "+builder+" ") {
			t.Errorf("bundleBuildArgs(%q) = %v", builder, args)
		}
	}
}

func TestCaptureAssetsBelongToHarnessBundles(t *testing.T) {
	specs, root := loadDockerImageSpecs(t)
	for _, name := range []string{"claude-code", "codex", "copilot", "omp", "opencode", "pi", "shell"} {
		spec, ok := specNamed(specs, "harness-"+name)
		if !ok {
			t.Fatalf("missing %s bundle", name)
		}
		stageDir := filepath.Join(root, "build", "harness-bundles", harnessDir(name))
		if spec.contextDir != stageDir || spec.dockerfile != "Dockerfile" || spec.buildArgs[len(spec.buildArgs)-1] != stageDir {
			t.Errorf("%s does not build from its staged context: %+v", name, spec)
		}
		for _, asset := range []string{"main.ts", "runtime.ts", "types.ts", "settings.mjs", "settings-LICENSE.txt", "launch.sh"} {
			path := filepath.Join(root, "harness", "runtime", asset)
			if got := contains(spec.files, path); got != (name != "shell") {
				t.Errorf("%s watches %s = %t", name, asset, got)
			}
		}
		if !contains(spec.files, filepath.Join(root, "internal", "harnessbundle", "harnessbundle.go")) {
			t.Errorf("%s does not rebuild when the generator changes", name)
		}
	}
	platform, ok := specNamed(specs, platformSpecName)
	if !ok {
		t.Fatal("missing platform")
	}
	for _, file := range platform.files {
		if strings.HasPrefix(file, filepath.Join(root, "harness", "runtime")+string(filepath.Separator)) {
			t.Errorf("platform still owns harness exporter asset %s", file)
		}
	}
}

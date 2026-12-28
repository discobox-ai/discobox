package harness

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/discobox-ai/discobox/pkg/modelusage"
)

const (
	// ImageLayerLabelPrefix prefixes a *contributed* manifest layer's label
	// key. The suffix is the layer's name, conventionally "<NN>-<what>", and
	// layers merge in ascending lexical order of that suffix before the image's
	// own ImageLabel layer, which is always last (ADR 0086 §2).
	//
	// Ordering lives in the key rather than the payload so a layer's position
	// is fixed by the author who set it and readable without parsing anything,
	// the way a *.d directory orders its fragments.
	ImageLayerLabelPrefix = ImageLabel + "."

	// SandboxBaseLayer is the layer the sandbox agent's overlay contributes to
	// a manifest file: the base a template with no image is built on (ADR 0145
	// §3). Its presence is what proves a manifest file's template was built on
	// that overlay, which registration requires (ADR 0086 §1).
	SandboxBaseLayer = "10-sandbox-base"

	// PlatformLayer is the layer the platform bundle carries: the env,
	// volumes, groups, and seed files that are true of every box the platform
	// provisions. A harness bundle does not inherit it — a harness extends a
	// harness, never the platform — so the server composes it under the
	// harness bundle's own layers (ComposeBundleLabels, ADR 26-10-16-423 §2).
	PlatformLayer = "10-platform"

	// PlatformAPIVersion is the version of the platform a harness bundle runs
	// on. The platform layer declares the one it provides, and a harness names
	// the one it needs in its manifest's platformAPIVersion, rather than being
	// built FROM the platform it was tested with (ADR 26-10-16-423 §2).
	PlatformAPIVersion = "discobox.ai/platform/v1"

	// MetadataBuildArg and LayerMetadataBuildArg are the build arguments a
	// Dockerfile turns into its own ImageLabel and its contributed layer label
	// respectively. They are part of the build contract rather than either
	// consumer's private detail: the image watcher fills them in, and the
	// server reads them straight back out of a development manifest for an
	// image no daemon has built yet. Keep each in sync with the Dockerfile that
	// declares the matching ARG.
	MetadataBuildArg      = "HARNESS_METADATA"
	LayerMetadataBuildArg = "IMAGE_LAYER_METADATA"

	// BundleSourceDateEpoch is the time every file in a bundle is built with
	// (SOURCE_DATE_EPOCH, exported with rewrite-timestamp): 1980-01-01, the
	// development shell's own. A box fetches only the layers its store lacks
	// (ADR 26-10-16-423 §7), and a layer's bytes carry its files' times, so a
	// bundle built twice from the same files must be the same layers. The
	// image watcher builds with it; release:image spells it in Taskfile.yml,
	// and the watcher's tests fail when the two differ.
	BundleSourceDateEpoch = "315532800"

	// LayerNumberReserved is the exclusive upper bound of the "<NN>-" range
	// Discobox reserves for its own layers. A downstream image numbers from
	// here so it cannot silently replace one of ours by reusing its key.
	LayerNumberReserved = 50
)

// ImageLayer is one manifest layer with the label-key suffix it was named by.
type ImageLayer struct {
	Name     string
	Metadata ImageMetadata
}

// ResolveImageLabels returns the effective manifest an image's label set
// declares: every contributed layer, in ascending order of its name, with the
// image's own layer merged last.
//
// It reports whether a base layer was found. An image carrying none was not
// built FROM the sandbox agent base, which the caller rejects — the label set
// is the only evidence of lineage available without pulling filesystem layers.
//
// Layers are fragments, not manifests: none of them is validated here, because
// a base layer legitimately has no harness, no id, and no name. Only the merged
// result is an image contract, and only the caller validates it.
func ResolveImageLabels(labels map[string]string) (metadata ImageMetadata, hasBase bool, err error) {
	layers := make([]ImageLayer, 0, len(labels))
	for key, raw := range labels {
		name, ok := layerName(key)
		if !ok {
			continue
		}
		layer, err := parseImageLayer(name, raw)
		if err != nil {
			return ImageMetadata{}, false, err
		}
		if name == SandboxBaseLayer {
			hasBase = true
		}
		layers = append(layers, layer)
	}
	sort.Slice(layers, func(i, j int) bool { return layers[i].Name < layers[j].Name })

	ordered := make([]ImageMetadata, 0, len(layers)+1)
	for _, layer := range layers {
		ordered = append(ordered, layer.Metadata)
	}
	// The image's own layer is last by definition rather than by sorting: it is
	// the leaf's final word over everything it inherited. An image that
	// declares nothing has no such label at all, and is its inherited layers.
	if raw, ok := labels[ImageLabel]; ok {
		own, err := parseImageLayer(ImageLabel, raw)
		if err != nil {
			return ImageMetadata{}, false, err
		}
		ordered = append(ordered, own.Metadata)
	}
	return MergeImageMetadata(ordered...), hasBase, nil
}

// ComposeBundleLabels returns the effective manifest a harness bundle
// declares on the platform bundle the release pins: the platform's
// PlatformLayer, then every layer the harness bundle's labels carry, resolved
// as ResolveImageLabels resolves them (ADR 26-10-16-423 §2).
//
// The harness bundle must carry no platform layer of its own, nor the sandbox
// agent image's base layer: either means it was built FROM the platform, which
// pins the agent it was built with. It must name the platform API version it
// needs, and the platform must provide that one. Like ResolveImageLabels, only
// the merged result is a contract, and only the caller validates it.
func ComposeBundleLabels(platformLabels, harnessLabels map[string]string) (ImageMetadata, error) {
	for key := range harnessLabels {
		if name, ok := layerName(key); ok && (name == PlatformLayer || name == SandboxBaseLayer) {
			return ImageMetadata{}, fmt.Errorf("harness bundle carries the %s%s layer: it is built FROM the platform, and a harness extends a harness, never the platform", ImageLayerLabelPrefix, name)
		}
	}
	raw, ok := platformLabels[ImageLayerLabelPrefix+PlatformLayer]
	if !ok {
		return ImageMetadata{}, fmt.Errorf("platform bundle carries no %s%s layer", ImageLayerLabelPrefix, PlatformLayer)
	}
	platformLayer, err := parseImageLayer(PlatformLayer, raw)
	if err != nil {
		return ImageMetadata{}, fmt.Errorf("platform bundle: %w", err)
	}
	provided := strings.TrimSpace(platformLayer.Metadata.PlatformAPIVersion)
	if provided == "" {
		return ImageMetadata{}, fmt.Errorf("platform bundle's %s layer declares no platformAPIVersion", PlatformLayer)
	}
	own, _, err := ResolveImageLabels(harnessLabels)
	if err != nil {
		return ImageMetadata{}, err
	}
	needed := strings.TrimSpace(own.PlatformAPIVersion)
	if needed == "" {
		return ImageMetadata{}, fmt.Errorf("harness bundle names no platformAPIVersion: a harness says which platform it runs on, want %q", provided)
	}
	if needed != provided {
		return ImageMetadata{}, fmt.Errorf("harness bundle needs platform %q, and this server's platform is %q", needed, provided)
	}
	return MergeImageMetadata(platformLayer.Metadata, own), nil
}

// layerName returns the layer name a contributed layer's label key carries.
func layerName(key string) (string, bool) {
	key = strings.TrimSpace(key)
	if !strings.HasPrefix(key, ImageLayerLabelPrefix) {
		return "", false
	}
	name := strings.TrimSpace(strings.TrimPrefix(key, ImageLayerLabelPrefix))
	if name == "" {
		return "", false
	}
	return name, true
}

func parseImageLayer(name, raw string) (ImageLayer, error) {
	// A present-but-empty label is a build that forgot the argument, not an
	// image that declares nothing: `LABEL key=${ARG}` with no ARG passed sets
	// the key to "". Saying which argument was missed beats "unexpected end of
	// JSON input", and beats treating the layer as absent — that would report
	// the base image as not being the base image.
	if strings.TrimSpace(raw) == "" {
		arg := MetadataBuildArg
		if name != ImageLabel {
			arg = LayerMetadataBuildArg
		}
		return ImageLayer{}, fmt.Errorf("image label %q is empty: the image was built without its %s build argument", name, arg)
	}
	var metadata ImageMetadata
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &metadata); err != nil {
		return ImageLayer{}, fmt.Errorf("parse image layer %q: %w", name, err)
	}
	switch version := strings.TrimSpace(metadata.APIVersion); version {
	case "", ImageAPIVersion, LegacyImageAPIVersion:
	default:
		return ImageLayer{}, fmt.Errorf("image layer %q declares unsupported apiVersion %q; want %q", name, version, ImageAPIVersion)
	}
	return ImageLayer{Name: name, Metadata: metadata}, nil
}

// MergeImageMetadata merges layers in the order given, later over earlier.
//
// Lists merge by identity, never by position: a volume by its path, a file by
// its path, a secret by its name. A later layer replaces the entry in place and
// appends the ones it adds, so a base's ordering survives a leaf overriding one
// member of it. Positional merging would make "the third volume" load-bearing
// between files written by people who have never seen each other's.
//
// There is no unset: a later layer overrides an entry and removes none.
func MergeImageMetadata(layers ...ImageMetadata) ImageMetadata {
	var out ImageMetadata
	for _, layer := range layers {
		if version := strings.TrimSpace(layer.APIVersion); version != "" {
			out.APIVersion = version
		}
		if version := strings.TrimSpace(layer.PlatformAPIVersion); version != "" {
			out.PlatformAPIVersion = version
		}
		if !layer.Platform.IsZero() {
			out.Platform = layer.Platform
		}
		if !layer.ImageKind.IsZero() {
			out.ImageKind = layer.ImageKind
		}
		if account := strings.TrimSpace(layer.Account); account != "" {
			out.Account = account
		}
		if shell := strings.TrimSpace(layer.Shell); shell != "" {
			out.Shell = shell
		}
		out.Env = mergeEnv(out.Env, layer.Env)
		out.Volumes = mergeVolumes(out.Volumes, layer.Volumes)
		out.AdditionalGroups = mergeStringSet(out.AdditionalGroups, layer.AdditionalGroups)
		out.Features.Desktop = out.Features.Desktop || layer.Features.Desktop
		out.Features.Docker = out.Features.Docker || layer.Features.Docker
		out.Harness = mergeHarness(out.Harness, layer.Harness)
	}
	return out
}

func mergeEnv(base, over map[string]string) map[string]string {
	if len(over) == 0 {
		return base
	}
	if base == nil {
		base = make(map[string]string, len(over))
	}
	for key, value := range over {
		if key = strings.TrimSpace(key); key != "" {
			base[key] = value
		}
	}
	return base
}

func mergeVolumes(base, over []Volume) []Volume {
	for _, volume := range over {
		key := strings.TrimSpace(volume.Path)
		replaced := false
		for i := range base {
			if strings.TrimSpace(base[i].Path) == key {
				base[i], replaced = volume, true
				break
			}
		}
		if !replaced {
			base = append(base, volume)
		}
	}
	return base
}

func mergeStringSet(base, over []string) []string {
	for _, group := range over {
		group = strings.TrimSpace(group)
		if group == "" {
			continue
		}
		seen := false
		for _, existing := range base {
			if existing == group {
				seen = true
				break
			}
		}
		if !seen {
			base = append(base, group)
		}
	}
	return base
}

func mergeHarness(base, over *Image) *Image {
	if over == nil {
		return base
	}
	if base == nil {
		base = &Image{}
	}
	merged := *base
	if id := strings.TrimSpace(over.ID); id != "" {
		// A layer naming a different harness is that harness's author's: it
		// shows nothing of the harness it was built from, whose vendor and
		// mark are someone else's, unless it declares them again. A layer
		// beneath that named no harness is this one's own.
		if base := strings.TrimSpace(merged.ID); base != "" && id != base {
			merged.Presentation = Presentation{}
		}
		merged.ID = id
	}
	if name := strings.TrimSpace(over.Name); name != "" {
		merged.Name = name
	}
	merged.Presentation = mergePresentation(merged.Presentation, over.Presentation)
	if len(over.RunCommand) > 0 {
		merged.RunCommand = append([]string{}, over.RunCommand...)
	}
	if len(over.RelaunchCommand) > 0 {
		merged.RelaunchCommand = append([]string{}, over.RelaunchCommand...)
	}
	// A layer declaring credential documents declares them all: a file's
	// schema goes with the list that names it.
	if !over.Empty() {
		merged.Declaration = over.Declaration
	}
	// A layer declaring providers declares them all: a provider's routes and
	// sign-in go together, and a merge of two lists could pair one's with the
	// other's.
	if over.Providers != nil {
		merged.Providers = over.Providers
	}
	// A layer can say the harness works with no login, and can't take that
	// back from the layer beneath it.
	merged.SignInOptional = merged.SignInOptional || over.SignInOptional
	merged.Files = mergeFiles(merged.Files, over.Files)
	merged.Secrets = mergeSecrets(merged.Secrets, over.Secrets)
	// A host is its own identity, so egress hosts accumulate: a layer adds the
	// hosts it needs and removes none the image beneath it needed.
	merged.EgressHosts = mergeStringSet(append([]string(nil), merged.EgressHosts...), over.EgressHosts)
	// Usage routes accumulate as egress hosts do: a layer declares the
	// providers it reaches and removes none the image beneath it declared.
	merged.Usage = mergeUsage(slices.Clone(merged.Usage), over.Usage)
	merged.Hooks = mergeHooks(merged.Hooks, over.Hooks)
	return &merged
}

// mergeHooks merges a layer's hook declaration over the one beneath, as
// every other list merges (ADR 0086): a layer adds the events its own wiring
// publishes and removes none the wiring beneath it publishes, and a provider
// it names wins. A layer that declares nothing inherits the declaration, and
// one that declares only an empty list still makes the merged one declared.
func mergeHooks(base, over *ImageHooks) *ImageHooks {
	if over == nil {
		return base
	}
	merged := ImageHooks{Events: []string{}}
	if base != nil {
		merged.Provider = base.Provider
		merged.Events = append(merged.Events, base.Events...)
	}
	if provider := strings.TrimSpace(over.Provider); provider != "" {
		merged.Provider = provider
	}
	for _, event := range over.Events {
		if !slices.Contains(merged.Events, event) {
			merged.Events = append(merged.Events, event)
		}
	}
	return &merged
}

// mergePresentation takes each presentation field a layer declares over the
// one beneath it, the way name always has.
func mergePresentation(base, over Presentation) Presentation {
	for _, field := range []struct {
		base *string
		over string
	}{
		{&base.Description, over.Description},
		{&base.Vendor, over.Vendor},
		{&base.Icon, over.Icon},
		{&base.AccentColor, over.AccentColor},
		{&base.Homepage, over.Homepage},
	} {
		if value := strings.TrimSpace(field.over); value != "" {
			*field.base = value
		}
	}
	return base
}

func mergeFiles(base, over []File) []File {
	for _, file := range over {
		key := strings.TrimSpace(file.Path)
		replaced := false
		for i := range base {
			if strings.TrimSpace(base[i].Path) == key {
				base[i], replaced = file, true
				break
			}
		}
		if !replaced {
			base = append(base, file)
		}
	}
	return base
}

func mergeSecrets(base, over []Secret) []Secret {
	for _, secret := range over {
		key := strings.TrimSpace(secret.Name)
		replaced := false
		for i := range base {
			if strings.TrimSpace(base[i].Name) == key {
				base[i], replaced = secret, true
				break
			}
		}
		if !replaced {
			base = append(base, secret)
		}
	}
	return base
}

func mergeUsage(base, over []modelusage.Route) []modelusage.Route {
	for _, route := range over {
		if !slices.ContainsFunc(base, func(existing modelusage.Route) bool {
			return existing.Format == route.Format && slices.Equal(existing.Hosts, route.Hosts) && slices.Equal(existing.Paths, route.Paths)
		}) {
			base = append(base, route)
		}
	}
	return base
}

// DeclaredFilePaths are the paths of the harness files a bundle's labels
// declare, in every layer they carry, read leniently: each layer is decoded
// only as far as its files' paths, so a bundle built before a key was retired
// (saveBack, say) still answers. It is for telling a bundle's files from a
// person's on a config registered before the two were kept apart (ADR
// 26-12-18-506 §3), never for running the bundle, which ResolveImageLabels
// judges whole.
func DeclaredFilePaths(labels map[string]string) ([]string, error) {
	var paths []string
	for key, raw := range labels {
		if _, ok := layerName(key); !ok && key != ImageLabel {
			continue
		}
		var layer struct {
			Harness *struct {
				Files []struct {
					Path string `json:"path"`
				} `json:"files"`
			} `json:"harness"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &layer); err != nil {
			return nil, fmt.Errorf("parse image layer %q: %w", key, err)
		}
		if layer.Harness == nil {
			continue
		}
		for _, file := range layer.Harness.Files {
			if !slices.Contains(paths, file.Path) {
				paths = append(paths, file.Path)
			}
		}
	}
	slices.Sort(paths)
	return paths, nil
}

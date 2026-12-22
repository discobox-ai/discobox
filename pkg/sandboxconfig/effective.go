package sandboxconfig

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
)

// Config is the flat, fully-merged shape sandbox-agent decodes. It is
// Effective(Document)'s result, written verbatim (plus a sibling
// _provenance key) to /etc/discobox/sandbox.json by pool-agent.
type Config struct {
	APIVersion   string       `json:"apiVersion"`
	SandboxID    string       `json:"sandboxId"`
	Provider     Provider     `json:"provider"`
	AgentRuntime AgentRuntime `json:"agentRuntime"`
	Sources      []Source     `json:"sources,omitempty"`

	Harness Harness `json:"harness"`

	Model               string   `json:"model,omitempty"`
	ModelReasoningLevel string   `json:"modelReasoningLevel,omitempty"`
	ModelServiceTier    string   `json:"modelServiceTier,omitempty"`
	Prompt              []string `json:"prompt,omitempty"`
	// Description, Tags and MetaName seed the sandbox's meta file when it has
	// none (ADR 0136, ADR 26-11-16-207 §4).
	Description string            `json:"description,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
	MetaName    string            `json:"metaName,omitempty"`
	User        User              `json:"user"`
	// Git is authorship, not run identity (ADR 0042 §1). Single-writer: no
	// image or project layer contributes to it.
	Git GitIdentity `json:"git"`

	Env       map[string]string `json:"env,omitempty"`
	ProxyEnvs []string          `json:"proxyEnvs,omitempty"`

	Files                   []File           `json:"files,omitempty"`
	Volumes                 []harness.Volume `json:"volumes,omitempty"`
	AdditionalGroups        []string         `json:"additionalGroups,omitempty"`
	Secrets                 []harness.Secret `json:"secrets,omitempty"`
	WorkingDirectorySubpath string           `json:"workingDirectorySubpath,omitempty"`

	// Skills are installed into the harness's skill directories on the
	// primary terminal's first launch, after the image's and the repository's
	// (ADR 26-10-09-395 §3).
	Skills Skills `json:"skills,omitempty"`

	// SkillsSources are linked into the same directories after Skills, in
	// order, each replacing a skill of its name (ADR 26-10-14-294 §§3–4).
	SkillsSources []SkillsSource `json:"skillsSources,omitempty"`

	// Features turns the box's features off by name; every one not turned
	// off here is provisioned (ADR 26-10-16-423 §4).
	Features map[string]Feature `json:"features,omitempty"`
}

// Harness is the effective, fully-resolved harness contract: exactly one
// harness per sandbox, already selected — there is nothing left to resolve
// at boot.
type Harness struct {
	// SaveBack and CaptureBaseline are a record's from before save-back was
	// removed, rendered where that release rendered them, so a box it built
	// boots on the bytes it was built with (ADR 26-12-18-506 §6).
	SaveBack        json.RawMessage `json:"saveBack,omitempty"`
	CaptureBaseline json.RawMessage `json:"captureBaseline,omitempty"`
	// Declaration is which of the box's files are credential documents.
	harnesscred.Declaration
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	RunCommand      []string `json:"runCommand"`
	RelaunchCommand []string `json:"relaunchCommand,omitempty"`
}

// Provenance is diagnostic only: the raw per-layer inputs Effective merged,
// for a human or inspection tool to see which layer contributed a given
// effective value. Its schema is free to change without a version bump, and
// no runtime component decodes it.
type Provenance struct {
	Runtime RuntimeLayer  `json:"runtime"`
	Image   ImageLayer    `json:"image"`
	Project *ProjectLayer `json:"project,omitempty"`
}

// Effective merges a Document's three layers into one Config, per the merge
// rules in docs/adr/0012 §2. Each rule is applied by field category:
// single-writer fields copy from their one owning layer, override-grant
// fields take the image's value unless the project sets a non-empty
// replacement, Files overlays by path, and Env is additive-default (image
// fills only the keys runtime did not set).
//
// apiVersion is the sandbox.json version written: the pool chooses it for the
// agent the sandbox is pinned to (WriteAPIVersion), since only it holds that
// agent's bundle.
func Effective(doc Document, apiVersion string) (Config, Provenance) {
	cfg := Config{
		APIVersion:   apiVersion,
		SandboxID:    doc.Runtime.SandboxID,
		Provider:     doc.Runtime.Provider,
		AgentRuntime: doc.Runtime.AgentRuntime,
		Sources:      cloneSources(doc.Runtime.Sources),

		Model:               doc.Runtime.Model,
		ModelReasoningLevel: doc.Runtime.ModelReasoningLevel,
		ModelServiceTier:    doc.Runtime.ModelServiceTier,
		Prompt:              cloneStrings(doc.Runtime.Prompt),
		Description:         doc.Runtime.Description,
		Tags:                maps.Clone(doc.Runtime.Tags),
		MetaName:            doc.Runtime.MetaName,
		User:                doc.Runtime.User,
		Git:                 doc.Runtime.Git,
		Skills:              doc.Runtime.Skills.clone(),
		SkillsSources:       append([]SkillsSource(nil), doc.Runtime.SkillsSources...),
		Features:            maps.Clone(doc.Runtime.Features),

		Volumes:          cloneVolumes(doc.Image.Volumes),
		AdditionalGroups: cloneStrings(doc.Image.AdditionalGroups),
		Secrets:          append([]harness.Secret(nil), doc.Image.Secrets...),
	}

	cfg.Harness = Harness{
		SaveBack:        doc.Image.SaveBack,
		CaptureBaseline: legacyCaptureBaseline(doc),
		Declaration:     doc.Image.Declaration,
		ID:              doc.Image.HarnessID,
		Name:            doc.Image.HarnessName,
		Description:     doc.Image.HarnessDescription,
		RunCommand:      overrideGrant(doc.Image.RunCommand, projectRunCommand(doc.Project)),
		RelaunchCommand: overrideGrant(doc.Image.RelaunchCommand, projectRelaunchCommand(doc.Project)),
	}

	cfg.Env = mergeEnv(doc.Image.Env, doc.Runtime.Env)
	cfg.ProxyEnvs = cloneStrings(doc.Runtime.ProxyEnvs)
	cfg.Files = mergeFiles(doc.Image.Files, doc.Runtime.Files, doc.Project)

	if doc.Project != nil {
		cfg.WorkingDirectorySubpath = doc.Project.WorkingDirectorySubpath
	}

	prov := Provenance(doc)
	// Skills are in Config whole; a second copy here would double the
	// largest thing in the bootstrap for a diagnostic nobody reads them from.
	prov.Runtime.Skills = nil
	return cfg, prov
}

func overrideGrant(imageValue, projectValue []string) []string {
	if len(projectValue) > 0 {
		return cloneStrings(projectValue)
	}
	return cloneStrings(imageValue)
}

func projectRunCommand(project *ProjectLayer) []string {
	if project == nil {
		return nil
	}
	return project.RunCommand
}

func projectRelaunchCommand(project *ProjectLayer) []string {
	if project == nil {
		return nil
	}
	return project.RelaunchCommand
}

// mergeEnv is additive-default: it starts from the image's map, then runtime
// entries fill in and override. Image contributes only keys runtime did not
// set.
func mergeEnv(image, runtime map[string]string) map[string]string {
	if len(image) == 0 && len(runtime) == 0 {
		return nil
	}
	out := make(map[string]string, len(image)+len(runtime))
	for k, v := range image {
		out[k] = v
	}
	for k, v := range runtime {
		out[k] = v
	}
	return out
}

// mergeFiles overlays image and runtime entries by path (a later entry with a
// matching path replaces, a new path appends), then appends the project's
// FilesAdd entries whose path is not already present.
func mergeFiles(image, runtime []File, project *ProjectLayer) []File {
	order := make([]string, 0, len(image)+len(runtime))
	byPath := make(map[string]File, len(image)+len(runtime))
	upsert := func(f File) {
		if _, exists := byPath[f.Path]; !exists {
			order = append(order, f.Path)
		}
		byPath[f.Path] = f
	}
	for _, f := range image {
		upsert(f)
	}
	for _, f := range runtime {
		upsert(f)
	}
	if project != nil {
		for _, f := range project.FilesAdd {
			if _, exists := byPath[f.Path]; exists {
				continue
			}
			upsert(f)
		}
	}
	if len(order) == 0 {
		return nil
	}
	out := make([]File, 0, len(order))
	for _, path := range order {
		out = append(out, byPath[path])
	}
	return out
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string{}, in...)
}

func cloneSources(in []Source) []Source {
	if len(in) == 0 {
		return nil
	}
	return append([]Source{}, in...)
}

func cloneVolumes(in []harness.Volume) []harness.Volume {
	if len(in) == 0 {
		return nil
	}
	return append([]harness.Volume{}, in...)
}

// legacyCaptureBaseline is a record's capture baseline as the release before
// save-back was removed rendered it: the stored baseline with projectFiles,
// its last field, replaced by the paths the project layer adds. The other
// fields are kept as stored, in their order, so the bytes match.
func legacyCaptureBaseline(doc Document) json.RawMessage {
	if len(doc.Runtime.CaptureBaseline) == 0 {
		return nil
	}
	var baseline struct {
		HarnessConfigID json.RawMessage `json:"harnessConfigId"`
		ConfigRevision  json.RawMessage `json:"configRevision"`
		ManifestDigest  json.RawMessage `json:"manifestDigest"`
		SecretRevisions json.RawMessage `json:"secretRevisions,omitempty"`
		Files           json.RawMessage `json:"files,omitempty"`
		ProjectFiles    []string        `json:"projectFiles,omitempty"`
	}
	if err := json.Unmarshal(doc.Runtime.CaptureBaseline, &baseline); err != nil {
		return doc.Runtime.CaptureBaseline
	}
	baseline.ProjectFiles = nil
	if doc.Project != nil {
		for _, f := range doc.Project.FilesAdd {
			baseline.ProjectFiles = append(baseline.ProjectFiles, f.Path)
		}
	}
	data, err := json.Marshal(baseline)
	if err != nil {
		return doc.Runtime.CaptureBaseline
	}
	return data
}

// CredentialDeclaration is which of the box's files are credential
// documents: the harness's own declaration, or, in a sandbox.json with none,
// the credentialFiles and credentialSettings of its saveBack. A box gets
// such a file when this release's agent boots on a bootstrap an earlier
// release rendered: a pool not yet upgraded built the box for a server that
// had already pinned it to this agent, or a machine resumed on its old
// record. Nothing else is read from saveBack. ADR 26-12-18-506 §6 keeps
// such a box on its file; reading the declaration from it is the sponsor's
// decision on PR #2639.
func (h Harness) CredentialDeclaration() (harnesscred.Declaration, error) {
	if len(h.CredentialFiles) > 0 || len(h.SaveBack) == 0 {
		return h.Declaration, nil
	}
	var saveBack harnesscred.Declaration
	if err := json.Unmarshal(h.SaveBack, &saveBack); err != nil {
		return harnesscred.Declaration{}, fmt.Errorf("read the credential declaration from saveBack: %w", err)
	}
	return saveBack, nil
}

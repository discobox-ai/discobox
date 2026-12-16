package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
)

// ImageAPIVersion is the contract version for the payload carried by
// ImageLabel, and the one every manifest declares.
const ImageAPIVersion = "discobox.ai/image/v1"

// LegacyImageAPIVersion is the same contract under the namespace it was first
// published in, which Discobox does not own. Bundles already in registries
// carry it in their labels, so a layer declaring it is still read. It is read
// as it stands, not rewritten to ImageAPIVersion: the composed manifest's
// digest is a config's pin, and rewriting it would move the pins of every
// config snapshotted from such a bundle with nothing in the bundle changed.
// It stays read until an image/v2: third-party bundles built FROM a legacy one
// inherit its label, and nothing rewrites them (ADR 26-11-24-519 §5).
const LegacyImageAPIVersion = "discobox.dev/image/v1"

// ImageMetadata is the full non-secret payload a harness image declares: env
// defaults, declarative volumes, supplementary OS groups the sandbox user
// needs, what the sandbox's platform has, and the harness contract. A bundle
// carries it in its labels (ImageLabel and the layers beside it), which
// resolve through ResolveImageLabels.
type ImageMetadata struct {
	APIVersion string `json:"apiVersion"`
	// PlatformAPIVersion is the platform a bundle runs on (PlatformAPIVersion,
	// the constant): the one the platform bundle's layer provides, and the one
	// a harness bundle's own layer needs (ComposeBundleLabels).
	PlatformAPIVersion string `json:"platformAPIVersion,omitempty"`
	// Platform and ImageKind are read only to be refused: a harness is a
	// bundle, whose steps select the platform they run on, and the kind of box
	// is its pool's (ADR 26-11-01-122), so a label naming either is refused at
	// registration rather than ignored.
	Platform  platform.Platform  `json:"platform,omitzero"`
	ImageKind platform.ImageKind `json:"imageKind,omitzero"`
	// Account is the one account a sandbox without POSIX ids runs as, by its
	// name alone (ADR 0145 §5). Shell is the login shell a terminal types its
	// commands into (ADR 0027) on such a sandbox. On Linux both come from the
	// account the sandbox resolves from its own passwd database (ADR 0025), so
	// a Linux manifest declares neither.
	Account string            `json:"account,omitempty"`
	Shell   string            `json:"shell,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Volumes []Volume          `json:"volumes,omitempty"`
	// AdditionalGroups names OS groups (already present in the image, e.g.
	// "docker" from the docker-ce package) the sandbox user is added to at
	// boot, alongside its own primary group. An image needs this when a
	// tool it ships (like the Docker CLI) checks group membership rather
	// than relying solely on the sudo access every sandbox user already has.
	//
	// A group here grants access to a host object only when its GID inside
	// the image matches the one on that object — a sandbox container is
	// privileged, so it sees the host's /dev/kvm with the host's numeric
	// owners. Package installs allocate system GIDs in their own order, so the
	// sandbox base image pins kvm's (sandbox-agent/REVIEW.md). A group whose
	// GID diverges is membership in a group that owns nothing,
	// which fails as a permission error rather than as anything louder.
	AdditionalGroups []string `json:"additionalGroups,omitempty"`
	Features         Features `json:"features,omitzero"`
	Harness          *Image   `json:"harness,omitempty"`
}

// Features is what a sandbox's filesystem provides beyond running commands,
// declared by the layer that ships it. A feature the manifest does not declare
// is one the sandbox does not have: absence lives in the document rather than
// in a probe at runtime (ADR 0145 §3), so what a platform lacks is read, never
// discovered. Like every other field a later layer may add a feature and may
// not take one away.
type Features struct {
	// Desktop is the socket-activated X display a sandbox's windows open on.
	Desktop bool `json:"desktop,omitempty"`
	// Docker is the nested Docker daemon, with the runc wrapper that injects
	// the pool's trust into its containers (ADR 0020).
	Docker bool `json:"docker,omitempty"`
}

// ValidateFor reports whether a resolved manifest describes something a
// sandbox whose platform's OS is goos can be, as GOOS spells it. It judges the
// merged result, never a layer: a layer is a fragment (ResolveImageLabels).
//
// A Linux sandbox is a container whose account comes from its own passwd
// database, so it names neither an account nor a shell. Every other platform
// is a VM template (ADR 0145): it names its one account and its shell, and
// declares none of the Linux container mechanisms — volumes, supplementary
// groups, the desktop, nested Docker — because a VM has nothing to bind them
// to and no group to put an account in. Each is refused rather than ignored,
// so a manifest never claims something its sandbox will not have.
func (m ImageMetadata) ValidateFor(goos string) error {
	if m.Harness != nil {
		if err := m.Harness.ValidatePresentation(); err != nil {
			return fmt.Errorf("harness %w", err)
		}
		if err := m.Harness.ValidateProviders(); err != nil {
			return fmt.Errorf("harness providers: %w", err)
		}
	}
	if m.Harness != nil && m.Harness.SaveBack != nil {
		if err := m.Harness.SaveBack.Validate(); err != nil {
			return fmt.Errorf("harness save-back: %w", err)
		}
	}
	account, shell := strings.TrimSpace(m.Account), strings.TrimSpace(m.Shell)
	if sandboxuser.HasPOSIXIDs(goos) {
		if account != "" {
			return fmt.Errorf("a %s manifest names no account: the sandbox resolves its own from its passwd database", goos)
		}
		if shell != "" {
			return fmt.Errorf("a %s manifest names no shell: it is the login shell of the account the sandbox resolves", goos)
		}
		return nil
	}
	if account == "" {
		return fmt.Errorf("a %s manifest must name the one account its sandbox runs as", goos)
	}
	if strings.ContainsAny(account, " \t\r\n/\\") {
		return fmt.Errorf("account %q is not an account name: a manifest names the account alone", m.Account)
	}
	if shell == "" {
		return fmt.Errorf("a %s manifest must name the shell its terminals run", goos)
	}
	paths := sandboxpath.For(platform.Platform{OS: goos})
	if !paths.IsAbs(shell) {
		return fmt.Errorf("shell %q must be an absolute %s path", m.Shell, goos)
	}
	if len(m.Volumes) > 0 && !paths.Volumes() {
		return fmt.Errorf("a %s manifest declares no volumes: they are a Linux container mechanism, and its sandbox has nothing to bind them to", goos)
	}
	if len(m.AdditionalGroups) > 0 {
		return fmt.Errorf("a %s manifest declares no additionalGroups: its sandbox has one account and no POSIX groups", goos)
	}
	if m.Features.Desktop {
		return fmt.Errorf("a %s manifest declares no desktop: the X desktop is the Linux base image's", goos)
	}
	if m.Features.Docker {
		return fmt.Errorf("a %s manifest declares no nested Docker: it is a Linux container mechanism", goos)
	}
	return nil
}

// VolumeKind selects which primary volume backs a declared path.
type VolumeKind string

const (
	VolumeData  VolumeKind = "data"
	VolumeCache VolumeKind = "cache"
)

// VolumeScope says who a cache path is shared with. It exists because sharing a
// cache directory is safe exactly when nothing in it is owned by one particular
// user, and only the image knows which of its paths are like that (ADR 0094 on
// the pool cache).
//
// The default is deliberately the safe one: a path that says nothing is scoped
// to the sandbox user, because that is what a cache directory filled by the
// sandbox user needs, and because an image that forgets to think about this at
// all should not get the answer that hands one user's files to another. Sharing
// is the claim that has to be made out loud.
type VolumeScope string

const (
	// VolumeScopeUser gives each sandbox user their own copy of the path. It is
	// what an unset scope means.
	VolumeScopeUser VolumeScope = "user"
	// VolumeScopeShared puts every sandbox in the pool on one directory,
	// whoever they run as. Only correct where nothing below the path belongs to
	// a user: /nix is root-owned, world-readable, content-addressed, and reached
	// through a root daemon, so two uids on one store is what nix is built for.
	VolumeScopeShared VolumeScope = "shared"
)

// Volume is an image-declared path the sandbox-agent wires from a primary
// volume during boot. Path may contain the %HOME% token; UID and GID accept
// either a JSON number or a runtime token (%UID%/%GID%); Mode is an octal
// string (e.g. "0755"). All are resolved at mount time via ResolveVolumes.
//
// Scope applies to cache paths only and defaults to VolumeScopeUser. It is not
// derivable from UID: that field says who owns the mountpoint, and a path that
// declares no owner at all is still filled by the sandbox user -- so inferring
// "shareable" from "uid 0" would make the unstated case the dangerous one.
//
// ExcludeFromExport applies to data paths only: the path's backing directory,
// and every declared path beneath it, is left out of an export (ADR 0129 §2).
// It is for what was installed into a sandbox or can be rebuilt -- a nested
// daemon's store, a package manager's prefix -- never for the user's work.
// Absent means the path travels.
type Volume struct {
	Path              string      `json:"path"`
	Volume            VolumeKind  `json:"volume"`
	Scope             VolumeScope `json:"scope,omitempty"`
	ExcludeFromExport bool        `json:"excludeFromExport,omitempty"`
	UID               ScalarToken `json:"uid,omitempty"`
	GID               ScalarToken `json:"gid,omitempty"`
	Mode              string      `json:"mode,omitempty"`
}

// ScalarToken holds a JSON scalar that is either an integer literal or a token
// string. An empty value means the field was omitted.
type ScalarToken string

func (s *ScalarToken) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*s = ""
		return nil
	}
	if b[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		*s = ScalarToken(str)
		return nil
	}
	*s = ScalarToken(string(b))
	return nil
}

func (s ScalarToken) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(s))
}

// ContainerRuntimeStatePaths are the state directories of the container
// runtimes a box can run: Docker's, containerd's, and Kubernetes' (kubelet,
// etcd, k3s). None is a declared volume (ADR 26-11-23-993 §1): a machine's
// data root can be FUSE, where the kernel refuses an overlay upper directory,
// so they stay on the box's root -- the sandbox base image's VOLUMEs in a
// container, the root disk on a machine. A box made before keeps an orphaned
// tree for the first two under its data root, which an export leaves out.
var ContainerRuntimeStatePaths = []string{
	"/var/lib/docker",
	"/var/lib/containerd",
	"/var/lib/kubelet",
	"/var/lib/etcd",
	"/var/lib/rancher",
}

// VolumeRuntime carries the runtime identity used to expand volume tokens.
type VolumeRuntime struct {
	Home string
	UID  int
	GID  int
}

// ResolvedVolume is a Volume with all tokens expanded and fields parsed. Scope
// is concrete here -- never empty -- so nothing downstream has to know what an
// unset scope meant.
type ResolvedVolume struct {
	Path              string
	Kind              VolumeKind
	Scope             VolumeScope
	ExcludeFromExport bool
	UID               *int
	GID               *int
	Mode              *os.FileMode
}

// ResolveVolumes expands every declared volume's tokens against the runtime
// identity and validates the result, judging each path by the rules of the
// sandbox's platform (ADR 0145 §6).
//
// A platform with no volumes refuses any declaration outright: declared
// volumes bind an image's paths onto a container's primary volumes, and a VM
// sandbox has nothing to bind them to. Refusing is what keeps `%UID%` and
// `%GID%` — tokens only a volume carries — to the platform where they mean
// something.
func ResolveVolumes(paths sandboxpath.Paths, volumes []Volume, rt VolumeRuntime) ([]ResolvedVolume, error) {
	if len(volumes) == 0 {
		return nil, nil
	}
	if !paths.Volumes() {
		return nil, errors.New("declared volumes are a Linux container mechanism, and a sandbox on this platform has nothing to bind them to")
	}
	out := make([]ResolvedVolume, 0, len(volumes))
	for idx, v := range volumes {
		// A volume path is a path inside the sandbox, judged by the sandbox's
		// platform rather than the host's. filepath here read
		// "/home/ada/.cache" as relative on a Windows host and refused every
		// declared volume — the control plane resolves these, and it runs
		// wherever the user does.
		volumePath := expandVolumeToken(v.Path, rt)
		if strings.TrimSpace(volumePath) == "" {
			return nil, fmt.Errorf("volume[%d]: path is required", idx)
		}
		if !paths.IsAbs(volumePath) {
			return nil, fmt.Errorf("volume %q: path must be absolute", volumePath)
		}
		if err := ValidateVolume(v); err != nil {
			return nil, fmt.Errorf("volume %q: %w", volumePath, err)
		}
		scope := v.Scope
		if scope == "" {
			// Filled in here and nowhere else, so an unset scope arrives
			// downstream as the user scope it means.
			scope = VolumeScopeUser
		}
		rv := ResolvedVolume{Path: paths.Clean(volumePath), Kind: v.Volume, Scope: scope, ExcludeFromExport: v.ExcludeFromExport}
		if uid, ok, err := resolveScalar(v.UID, rt); err != nil {
			return nil, fmt.Errorf("volume %q uid: %w", volumePath, err)
		} else if ok {
			rv.UID = &uid
		}
		if gid, ok, err := resolveScalar(v.GID, rt); err != nil {
			return nil, fmt.Errorf("volume %q gid: %w", volumePath, err)
		} else if ok {
			rv.GID = &gid
		}
		if mode := strings.TrimSpace(v.Mode); mode != "" {
			parsed, err := strconv.ParseUint(mode, 8, 32)
			if err != nil {
				return nil, fmt.Errorf("volume %q mode %q: %w", volumePath, mode, err)
			}
			m := fileModeFromPOSIX(uint32(parsed))
			rv.Mode = &m
		}
		out = append(out, rv)
	}
	return out, nil
}

// fileModeFromPOSIX converts a POSIX mode word -- what a declaration's octal
// "2775" means to chmod(1) -- into Go's os.FileMode.
//
// The two agree only on the low nine bits. POSIX carries setuid/setgid/sticky
// at 0o4000/0o2000/0o1000, while os.FileMode keeps them as ModeSetuid/
// ModeSetgid/ModeSticky far higher up, and os.Chmod looks at the Go flags
// alone. Casting the parsed number straight across therefore drops those three
// bits with no error anywhere: a volume declaring "2775" is created 0775, and
// an image handing a tree to a group by setgid -- the only way it can, when the
// uid that will use the tree is not known until the sandbox boots -- would find
// the bit simply gone and every directory created under it in the wrong group.
func fileModeFromPOSIX(mode uint32) os.FileMode {
	out := os.FileMode(mode & 0o777)
	for _, bit := range []struct {
		posix uint32
		flag  os.FileMode
	}{
		{0o4000, os.ModeSetuid},
		{0o2000, os.ModeSetgid},
		{0o1000, os.ModeSticky},
	} {
		if mode&bit.posix != 0 {
			out |= bit.flag
		}
	}
	return out
}

// ValidateVolume reports whether a declaration can be honored, without needing
// the runtime identity ResolveVolumes wants.
//
// It is separate so the control plane can reject a bad declaration where it
// reads the image label, naming the image, rather than letting it through to
// fail at boot four layers away. ResolveVolumes calls the same function, so the
// two ends cannot drift.
//
// A claim only a cache path can carry out is refused on a data path, and the
// reverse, rather than ignored: an image that makes one has misunderstood which
// volume it declared, and honoring it silently would leave it believing in
// behavior that never happens.
//   - A shared scope on a data path: a data volume is one sandbox's own tree,
//     so there is nobody to share it with.
//   - ExcludeFromExport on a cache path: a cache never travels, so there is
//     nothing to exclude it from.
func ValidateVolume(v Volume) error {
	switch v.Volume {
	case VolumeData, VolumeCache:
	default:
		return fmt.Errorf("unknown volume kind %q", v.Volume)
	}
	switch v.Scope {
	case "", VolumeScopeUser:
	case VolumeScopeShared:
		if v.Volume != VolumeCache {
			return fmt.Errorf("scope %q applies to cache paths only", v.Scope)
		}
	default:
		return fmt.Errorf("unknown scope %q", v.Scope)
	}
	if v.ExcludeFromExport && v.Volume != VolumeData {
		return errors.New("excludeFromExport applies to data paths only; a cache path never travels")
	}
	return nil
}

func resolveScalar(tok ScalarToken, rt VolumeRuntime) (int, bool, error) {
	s := strings.TrimSpace(string(tok))
	if s == "" {
		return 0, false, nil
	}
	switch s {
	case "%UID%":
		return rt.UID, true, nil
	case "%GID%":
		return rt.GID, true, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false, fmt.Errorf("invalid numeric or token value %q", s)
	}
	return n, true, nil
}

func expandVolumeToken(value string, rt VolumeRuntime) string {
	replacer := strings.NewReplacer(
		"%HOME%", rt.Home,
		"%UID%", strconv.Itoa(rt.UID),
		"%GID%", strconv.Itoa(rt.GID),
	)
	return replacer.Replace(value)
}

// HomeToken is the placeholder an image-declared env value uses for the
// sandbox user's home directory. It survives into sandbox.json whenever the
// pool agent cannot resolve that home, and the sandbox expands it on the way
// into a process environment -- the same treatment sandboxconfig.LocalSubnetsToken
// gets for the same reason (ADR 0033 §5).
const HomeToken = "%HOME%"

// ExpandEnvHomeTokens replaces HomeToken in every value of an image-declared
// env map with the sandbox user's home directory.
//
// An empty home leaves the token in place rather than substituting a blank.
// The pool agent only knows the home when the request stated it outright; the
// account otherwise lives in the image, where only the sandbox can look it up.
// Expanding to "" there would turn "$HOME/.config" into "/.config" -- a real
// path, pointing at the wrong place, indistinguishable downstream from one
// somebody meant.
func ExpandEnvHomeTokens(env map[string]string, home string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for key, value := range env {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if home == "" {
			out[key] = value
			continue
		}
		out[key] = strings.ReplaceAll(value, HomeToken, home)
	}
	return out
}

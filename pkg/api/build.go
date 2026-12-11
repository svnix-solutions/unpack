package api

import "time"

// BuildImageOptions are the settings of a build of a git repository on a machine.
type BuildImageOptions struct {
	// RepoURL is https://host/path, ssh://user@host[:port]/path or user@host:path.
	RepoURL string
	// SSHKey is a PEM-encoded private key for an ssh repository, for example a read-only deploy key.
	SSHKey string
	// KnownHosts are the trusted host keys for an ssh repository, in known_hosts format. Empty trusts the key the
	// server presents; it is returned in BuildResult.HostKey to pin for later builds.
	KnownHosts string
	// Token authenticates to an https repository, with TokenUser (default "x-access-token").
	Token     string
	TokenUser string
	// Ref is a branch, tag or full commit SHA. Empty means the default branch.
	Ref string
	// ContextPath is the build context relative to the repository root, and Dockerfile is relative to the context
	// (default "Dockerfile").
	ContextPath string
	Dockerfile  string
	BuildArgs   map[string]string
	// Target is the stage to build in a multi-stage Dockerfile.
	Target string
	// Image is the image name without a tag. The image is tagged with the short commit SHA, and with ExtraTag if set.
	Image    string
	ExtraTag string
	// PushMachines are names or IDs of machines to push the image to. The building machine always keeps it.
	PushMachines []string
	// Timeout bounds the whole build, pushes included. Zero means the machine's default (30 minutes).
	Timeout time.Duration
}

// BuildPhase is the stage a build is in.
type BuildPhase string

const (
	BuildPhaseCloning  BuildPhase = "cloning"
	BuildPhaseBuilding BuildPhase = "building"
	BuildPhasePushing  BuildPhase = "pushing"
)

// BuildEvent is progress from a running build: a new phase, a line of output, or a finished push.
type BuildEvent struct {
	Phase BuildPhase
	// MachineID is the machine being pushed to, for BuildPhasePushing.
	MachineID string
	Log       string
	// PushedMachineID is a push machine that now has the image.
	PushedMachineID string
}

// BuildResult describes a finished build.
type BuildResult struct {
	// Commit is the full SHA that was built.
	Commit string
	// ImageID is the content digest of the image config.
	ImageID string
	// Tags are the full image references, the short commit tag first.
	Tags []string
	// PushedMachineIDs are the push machines that got the image. BuildImage also returns them with an error, as
	// a failed push can follow successful ones.
	PushedMachineIDs []string
	// HostKey is the ssh server's host key in known_hosts format, for ssh repositories.
	HostKey string
}

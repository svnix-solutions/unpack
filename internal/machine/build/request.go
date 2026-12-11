package build

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/svnix-solutions/unpack/api/pb"
)

// buildOptions is a validated BuildImageRequest.
type buildOptions struct {
	repoURL  string
	endpoint *transport.Endpoint
	auth     *pb.GitAuth
	ref      string
	// contextPath and dockerfile are clean, slash-separated and relative: contextPath to the repository root,
	// dockerfile to the context.
	contextPath    string
	dockerfile     string
	buildArgs      map[string]string
	target         string
	image          string
	extraTag       string
	pushMachineIDs []string
	timeout        time.Duration
}

var (
	tagPattern       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	commitPattern    = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	buildArgPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	targetPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	errRefIsOption   = errors.New("ref must not start with '-'")
	errMissingSecret = errors.New("credentials are empty")
)

func parseRequest(req *pb.BuildImageRequest, allowLocalRepos bool) (*buildOptions, error) {
	opts := &buildOptions{
		repoURL:        strings.TrimSpace(req.RepoUrl),
		auth:           req.Auth,
		ref:            strings.TrimSpace(req.Ref),
		buildArgs:      req.BuildArgs,
		target:         req.Target,
		extraTag:       req.ExtraTag,
		pushMachineIDs: req.PushMachineIds,
		timeout:        DefaultTimeout,
	}

	if opts.repoURL == "" {
		return nil, errors.New("repository URL is required")
	}
	ep, err := transport.NewEndpoint(opts.repoURL)
	if err != nil {
		return nil, fmt.Errorf("repository URL: %w", err)
	}
	switch ep.Protocol {
	case "https", "ssh":
	case "file":
		if !allowLocalRepos {
			return nil, errors.New("repository URL: only https:// and ssh:// repositories are supported")
		}
	default:
		return nil, errors.New("repository URL: only https:// and ssh:// repositories are supported")
	}
	if ep.Protocol == "https" && (ep.User != "" || ep.Password != "") {
		return nil, errors.New("repository URL: put credentials in auth, not in the URL")
	}
	opts.endpoint = ep

	if err = checkAuth(req.Auth, ep.Protocol); err != nil {
		return nil, err
	}

	if strings.HasPrefix(opts.ref, "-") {
		return nil, errRefIsOption
	}
	if strings.ContainsAny(opts.ref, " \t\n~^:?*[\\") {
		return nil, fmt.Errorf("ref %q is not a valid branch, tag or commit", opts.ref)
	}

	if opts.contextPath, err = cleanRelPath(req.ContextPath, "context path"); err != nil {
		return nil, err
	}
	dockerfile := req.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	if opts.dockerfile, err = cleanRelPath(dockerfile, "Dockerfile path"); err != nil {
		return nil, err
	}
	if opts.dockerfile == "." {
		return nil, errors.New("Dockerfile path must name a file")
	}

	for k := range req.BuildArgs {
		if !buildArgPattern.MatchString(k) {
			return nil, fmt.Errorf("build arg %q is not a valid name", k)
		}
	}
	if opts.target != "" && !targetPattern.MatchString(opts.target) {
		return nil, fmt.Errorf("target %q is not a valid stage name", opts.target)
	}

	if req.Image == "" {
		return nil, errors.New("image name is required")
	}
	named, err := reference.ParseNormalizedNamed(req.Image)
	if err != nil {
		return nil, fmt.Errorf("image name: %w", err)
	}
	if !reference.IsNameOnly(named) {
		return nil, errors.New("image name must not have a tag or digest: the image is tagged with the commit")
	}
	opts.image = reference.FamiliarName(named)

	if opts.extraTag != "" && !tagPattern.MatchString(opts.extraTag) {
		return nil, fmt.Errorf("extra tag %q is not a valid tag", opts.extraTag)
	}

	if req.Timeout != nil {
		if err = req.Timeout.CheckValid(); err != nil {
			return nil, fmt.Errorf("timeout: %w", err)
		}
		if t := req.Timeout.AsDuration(); t != 0 {
			if t < time.Minute || t > MaxTimeout {
				return nil, fmt.Errorf("timeout must be between 1m and %s", MaxTimeout)
			}
			opts.timeout = t
		}
	}

	return opts, nil
}

func checkAuth(auth *pb.GitAuth, protocol string) error {
	if auth == nil || auth.Method == nil {
		return nil
	}
	switch m := auth.Method.(type) {
	case *pb.GitAuth_Ssh:
		if protocol != "ssh" {
			return errors.New("SSH key auth needs an ssh:// repository URL")
		}
		if strings.TrimSpace(m.Ssh.GetPrivateKey()) == "" {
			return fmt.Errorf("SSH key auth: %w", errMissingSecret)
		}
	case *pb.GitAuth_Token:
		if protocol != "https" {
			return errors.New("token auth needs an https:// repository URL")
		}
		if m.Token.GetToken() == "" {
			return fmt.Errorf("token auth: %w", errMissingSecret)
		}
	}
	return nil
}

// cleanRelPath returns p cleaned, or "." for empty. It must stay inside its base: no absolute paths and no "..".
func cleanRelPath(p, what string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ".", nil
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%s must be relative", what)
	}
	clean := path.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%s must not leave the repository", what)
	}
	return clean, nil
}

// tags returns the full image references for a build of the commit: the short commit, then the extra tag.
func (o *buildOptions) tags(commit string) []string {
	short := commit
	if len(short) > commitTagLength {
		short = short[:commitTagLength]
	}
	tags := []string{o.image + ":" + short}
	if o.extraTag != "" && o.extraTag != short {
		tags = append(tags, o.image+":"+o.extraTag)
	}
	return tags
}

// isCommit reports whether ref is a full commit SHA.
func isCommit(ref string) bool {
	return commitPattern.MatchString(ref)
}

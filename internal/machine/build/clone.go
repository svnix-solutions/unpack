package build

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// defaultTokenUser is the user name sent with a token when the request doesn't give one. GitHub needs it for app
// tokens and accepts it for personal access tokens; GitLab and Gitea accept any user name with a personal token.
const defaultTokenUser = "x-access-token"

type checkout struct {
	// dir is the repository's working tree.
	dir string
	// ref is what was checked out: a branch, tag or commit, for logs.
	ref    string
	commit string
	// hostKey is the ssh server's host key in known_hosts format, when the repository was reached over ssh.
	hostKey string
}

// clone checks out the requested ref of the repository into dir. Branches and tags are fetched shallow; a commit
// needs the full history, since servers don't have to serve a commit by its SHA. scratch is a directory outside dir
// for files the clone needs, like known_hosts. A bare clone has no working tree: read files from its commit.
func clone(ctx context.Context, opts *gitSource, dir, scratch string, bare bool, logf func(string, ...any) error) (
	*checkout, *git.Repository, error,
) {
	auth, hostKey, err := authMethod(opts, scratch)
	if err != nil {
		return nil, nil, err
	}

	co := &checkout{dir: dir}
	cloneOpts := &git.CloneOptions{
		URL:  opts.repoURL,
		Auth: auth,
		Tags: git.NoTags,
	}

	if isCommit(opts.ref) {
		cloneOpts.NoCheckout = true
		co.ref = opts.ref
	} else {
		name, err := resolveRef(ctx, opts.repoURL, auth, opts.ref)
		if err != nil {
			return nil, nil, err
		}
		cloneOpts.ReferenceName = name
		cloneOpts.SingleBranch = true
		cloneOpts.Depth = 1
		co.ref = name.Short()
	}

	if err = logf("Cloning %s (%s)", opts.repoURL, co.ref); err != nil {
		return nil, nil, err
	}
	repo, err := git.PlainCloneContext(ctx, dir, bare, cloneOpts)
	if err != nil {
		return nil, nil, describeCloneError(err)
	}
	co.hostKey = hostKey()

	if isCommit(opts.ref) {
		hash := plumbing.NewHash(opts.ref)
		if bare {
			if _, err = repo.CommitObject(hash); err != nil {
				return nil, nil, fmt.Errorf("commit %s: %w", opts.ref, describeObjectError(err))
			}
			co.commit = hash.String()
			return co, repo, nil
		}
		wt, err := repo.Worktree()
		if err != nil {
			return nil, nil, err
		}
		if err = wt.Checkout(&git.CheckoutOptions{Hash: hash, Force: true}); err != nil {
			return nil, nil, fmt.Errorf("check out commit %s: %w", opts.ref, err)
		}
	}

	head, err := repo.Head()
	if err != nil {
		return nil, nil, fmt.Errorf("read HEAD: %w", err)
	}
	co.commit = head.Hash().String()

	return co, repo, nil
}

// describeObjectError names a commit the repository doesn't have plainly.
func describeObjectError(err error) error {
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return errors.New("not in the repository")
	}
	return err
}

// resolveRef finds the reference to clone for ref: the default branch when empty, else a branch or tag of that name.
func resolveRef(ctx context.Context, url string, auth transport.AuthMethod, ref string) (plumbing.ReferenceName, error) {
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{url}})
	refs, err := remote.ListContext(ctx, &git.ListOptions{Auth: auth})
	if err != nil {
		return "", describeCloneError(err)
	}

	if ref == "" {
		for _, r := range refs {
			if r.Name() == plumbing.HEAD && r.Type() == plumbing.SymbolicReference {
				return r.Target(), nil
			}
		}
		return "", errors.New("the repository has no default branch; give a ref")
	}

	candidates := []plumbing.ReferenceName{
		plumbing.ReferenceName(ref),
		plumbing.NewBranchReferenceName(ref),
		plumbing.NewTagReferenceName(ref),
	}
	for _, c := range candidates {
		for _, r := range refs {
			if r.Name() == c && (c.IsBranch() || c.IsTag()) {
				return c, nil
			}
		}
	}
	return "", fmt.Errorf("no branch or tag named %q (give a full commit SHA to build a commit)", ref)
}

// authMethod returns the transport auth for the request, and a function returning the ssh host key seen, if any.
func authMethod(opts *gitSource, scratch string) (transport.AuthMethod, func() string, error) {
	noKey := func() string { return "" }

	if opts.endpoint.Protocol != "ssh" {
		if t := opts.auth.GetToken(); t != nil {
			user := t.Username
			if user == "" {
				user = defaultTokenUser
			}
			return &githttp.BasicAuth{Username: user, Password: t.Token}, noKey, nil
		}
		return nil, noKey, nil
	}

	user := opts.endpoint.User
	if user == "" {
		user = "git"
	}
	sshAuth := opts.auth.GetSsh()
	if sshAuth == nil {
		return nil, nil, errors.New("an ssh repository needs an SSH key")
	}
	keys, err := gitssh.NewPublicKeys(user, []byte(sshAuth.PrivateKey), "")
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return nil, nil, errors.New("the SSH key is protected by a passphrase; use a key without one")
		}
		return nil, nil, fmt.Errorf("parse SSH key: %w", err)
	}

	seen := &seenHostKey{}
	if strings.TrimSpace(sshAuth.KnownHosts) == "" {
		// Trust on first use: the caller gets the key in the result and pins it for later builds.
		keys.HostKeyCallback = seen.record(nil)
	} else {
		file := filepath.Join(scratch, "known_hosts")
		if err = os.WriteFile(file, []byte(sshAuth.KnownHosts+"\n"), 0o600); err != nil {
			return nil, nil, fmt.Errorf("write known_hosts: %w", err)
		}
		check, err := knownhosts.New(file)
		if err != nil {
			return nil, nil, fmt.Errorf("known hosts: %w", err)
		}
		keys.HostKeyCallback = seen.record(check)
	}

	return keys, seen.line, nil
}

// seenHostKey remembers the host key an ssh server presented.
type seenHostKey struct {
	mu  sync.Mutex
	key string
}

func (s *seenHostKey) record(check ssh.HostKeyCallback) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if check != nil {
			if err := check(hostname, remote, key); err != nil {
				var keyErr *knownhosts.KeyError
				if errors.As(err, &keyErr) {
					return fmt.Errorf("the server's host key %s %s doesn't match the trusted key",
						key.Type(), ssh.FingerprintSHA256(key))
				}
				return err
			}
		}
		s.mu.Lock()
		s.key = knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
		s.mu.Unlock()
		return nil
	}
}

func (s *seenHostKey) line() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key
}

func describeCloneError(err error) error {
	switch {
	case errors.Is(err, transport.ErrAuthenticationRequired):
		return errors.New("the repository needs credentials")
	case errors.Is(err, transport.ErrAuthorizationFailed):
		return errors.New("the credentials were refused")
	case errors.Is(err, transport.ErrRepositoryNotFound):
		return errors.New("repository not found, or the credentials can't read it")
	case errors.Is(err, transport.ErrEmptyRemoteRepository):
		return errors.New("the repository is empty")
	}
	return err
}

package component

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

// The keyless cosign identity every registry-published component must be signed
// with: the platform's reusable publish-component workflow, run by GitHub Actions
// (for a reusable workflow, the certificate's subject is the called workflow's own
// URL and ref, whichever repository calls it). Anyone can call the workflow, so
// this proves how an artifact was built, not who owns it: write access to the
// component's registry repository is what stands between a caller and an install,
// and the digest pin is what makes the content immutable.
const (
	SignerIssuer  = `^https://token\.actions\.githubusercontent\.com$`
	SignerSubject = `^https://github\.com/dantofa/platform/\.github/workflows/publish-component\.yml@.+$`
)

// signer is the identity registry sources are verified against.
func signer() *fluxcore.KeylessIdentity {
	return &fluxcore.KeylessIdentity{Issuer: SignerIssuer, Subject: SignerSubject}
}

// ErrNotPublished is what a Registry returns when a tag or digest is not in the
// repository.
var ErrNotPublished = errors.New("not published")

// Credentials authenticate to a registry. Empty uses the ambient Docker
// keychain (~/.docker/config.json, e.g. after `docker login`), which also covers
// an anonymous pull of a public package.
type Credentials struct {
	Username, Password string
}

// Registry is the OCI registry surface components need. Satisfied by the
// registry adapter.
type Registry interface {
	// Digest resolves repository:tag to its manifest digest, or ErrNotPublished.
	Digest(ctx context.Context, repository, tag string, creds Credentials) (string, error)
	// Fetch extracts the Flux artifact repository@digest into dir.
	Fetch(ctx context.Context, repository, digest, dir string, creds Credentials) error
	// Push publishes dir as the Flux artifact repository:tag, annotated with the
	// given source and revision, and returns its manifest digest.
	Push(ctx context.Context, repository, tag, dir, sourceURL, revision string, creds Credentials) (string, error)
}

// Reference is an OCI artifact reference: a repository (registry host and path,
// no scheme) plus an optional tag and digest.
type Reference struct {
	Repository string
	Tag        string
	Digest     string
}

var (
	// A registry host (with a dot or a port, or localhost) and a lowercase path.
	repositoryRE = regexp.MustCompile(`^(localhost|[a-z0-9.-]+\.[a-z0-9-]+|[a-z0-9.-]+:[0-9]+)(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+$`)
	tagRE        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// ParseReference reads "[oci://]host/path[:tag][@sha256:…]".
func ParseReference(s string) (Reference, error) {
	var r Reference
	rest := strings.TrimPrefix(s, "oci://")
	if repo, digest, ok := strings.Cut(rest, "@"); ok {
		if !fluxcore.IsDigest(digest) {
			return r, fmt.Errorf("%q: the digest must be sha256:<64 lowercase hex>", s)
		}
		rest, r.Digest = repo, digest
	}
	// A tag follows the last colon after the last slash (a colon before it is
	// the registry's port).
	if slash := strings.LastIndex(rest, "/"); slash >= 0 {
		if colon := strings.LastIndex(rest[slash:], ":"); colon >= 0 {
			rest, r.Tag = rest[:slash+colon], rest[slash+colon+1:]
			if !tagRE.MatchString(r.Tag) {
				return r, fmt.Errorf("%q: %q is not a valid tag", s, r.Tag)
			}
		}
	}
	if !repositoryRE.MatchString(rest) {
		return r, fmt.Errorf("%q is not a registry repository (host/path, lowercase, e.g. ghcr.io/dantofa/auth)", s)
	}
	r.Repository = rest
	return r, nil
}

// String writes the reference back without a scheme.
func (r Reference) String() string {
	s := r.Repository
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// URL is the oci:// URL of the repository, what an OCIRepository pulls.
func (r Reference) URL() string { return "oci://" + r.Repository }

// validateOCI checks spec.source.oci: a repository, optionally pinned to a
// digest, never a tag (the tag is always the revision, and a tag can move).
func validateOCI(s string) error {
	r, err := ParseReference(s)
	if err != nil {
		return err
	}
	if strings.HasPrefix(s, "oci://") {
		return fmt.Errorf("%q: write the repository without the oci:// scheme", s)
	}
	if r.Tag != "" {
		return fmt.Errorf("%q: give the repository alone, or pinned @sha256:...; its tag is always the revision", s)
	}
	return nil
}

// PublishOptions are the inputs to Publish beyond the bundle.
type PublishOptions struct {
	// Repository overrides spec.source.oci (without a digest).
	Repository string
	// Revision overrides spec.source.revision; it is also the tag. A full commit
	// SHA either way.
	Revision string
	// SourceURL overrides spec.source.url.
	SourceURL string
	Creds     Credentials
}

// PublishResult reports a published component artifact.
type PublishResult struct {
	Component  string `json:"component"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Digest     string `json:"digest"`
	// Ref is repository@digest: what to sign, and what `component install
	// oci://` takes.
	Ref string `json:"ref"`
}

// Publish pushes the bundle in dir to its registry repository as a Flux artifact
// tagged with its revision: its flux/ tree plus a component.yaml stamped with
// the source, revision and repository it was published as, so `component install
// oci://` can read everything it needs from the artifact alone. Signing is the
// caller's (the publish-component workflow's): it needs the CI's OIDC identity.
func Publish(ctx context.Context, reg Registry, dir string, opts PublishOptions) (PublishResult, error) {
	b, err := LoadBundle(dir)
	if err != nil {
		return PublishResult{}, err
	}
	m := b.Manifest
	res := PublishResult{Component: m.Metadata.Name}
	if opts.Revision != "" {
		m.Spec.Source.Revision = opts.Revision
	}
	if opts.SourceURL != "" {
		m.Spec.Source.URL = opts.SourceURL
	}
	repo := opts.Repository
	if repo == "" {
		repo = m.Spec.Source.OCI
	}
	if repo == "" {
		return res, fmt.Errorf("component %q has no spec.source.oci: name the repository to publish to with --repository", res.Component)
	}
	ref, err := ParseReference(repo)
	switch {
	case err != nil:
		return res, err
	case ref.Tag != "" || ref.Digest != "":
		return res, fmt.Errorf("%q: give the repository alone; the tag is the revision and the digest is the result", repo)
	}
	rev := m.Spec.Source.Revision
	if !fluxcore.IsCommitSHA(rev) {
		return res, fmt.Errorf("component %q is at revision %q, which is not a full commit SHA: "+
			"publish from a commit (--revision), since the revision is the artifact's tag", res.Component, rev)
	}
	m.Spec.Source.OCI = ref.Repository
	if err := m.Validate(); err != nil {
		return res, fmt.Errorf("component %q, as published: %w", res.Component, err)
	}

	stage, err := os.MkdirTemp("", "dctl-component-*")
	if err != nil {
		return res, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := StageFlux(dir, stage); err != nil {
		return res, err
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return res, err
	}
	if err := os.WriteFile(filepath.Join(stage, ManifestFile), data, 0o644); err != nil {
		return res, err
	}
	digest, err := reg.Push(ctx, ref.Repository, rev, stage, m.Spec.Source.URL, rev, opts.Creds)
	if err != nil {
		return res, fmt.Errorf("publishing component %q: %w", res.Component, err)
	}
	ref.Digest = digest
	res.Repository, res.Tag, res.Digest, res.Ref = ref.Repository, rev, digest, ref.String()
	return res, nil
}

// IsRemote reports whether an install argument names a registry artifact
// (oci://...) rather than a bundle directory.
func IsRemote(arg string) bool { return strings.HasPrefix(arg, "oci://") }

// LoadRemote reads a published component from its registry artifact:
// "oci://repository@sha256:…", or ":<tag>" which is resolved to the digest it
// points at now and pinned. The returned bundle has no directory: it installs
// from the registry on any cluster type.
func LoadRemote(ctx context.Context, reg Registry, arg string, creds Credentials) (Bundle, error) {
	ref, err := ParseReference(arg)
	if err != nil {
		return Bundle{}, err
	}
	if ref.Digest == "" {
		if ref.Tag == "" {
			return Bundle{}, fmt.Errorf("%q: give a digest (@sha256:...) or a tag to resolve", arg)
		}
		if ref.Digest, err = resolveDigest(ctx, reg, ref.Repository, ref.Tag, creds); err != nil {
			return Bundle{}, err
		}
	}
	ref.Tag = ""
	dir, err := os.MkdirTemp("", "dctl-component-*")
	if err != nil {
		return Bundle{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := reg.Fetch(ctx, ref.Repository, ref.Digest, dir, creds); err != nil {
		if errors.Is(err, ErrNotPublished) {
			return Bundle{}, fmt.Errorf("%s is not in the registry", ref)
		}
		return Bundle{}, fmt.Errorf("fetching %s: %w", ref, err)
	}
	b, err := LoadBundle(dir)
	if err != nil {
		return Bundle{}, fmt.Errorf("%s is not a component artifact: %w", ref, err)
	}
	b.Dir = ""
	b.Remote = &ref
	return b, nil
}

// resolveDigest is reg.Digest, with a not-published tag explained.
func resolveDigest(ctx context.Context, reg Registry, repository, tag string, creds Credentials) (string, error) {
	digest, err := reg.Digest(ctx, repository, tag, creds)
	if errors.Is(err, ErrNotPublished) {
		return "", fmt.Errorf("%s:%s is not published: has the publish-component workflow run for that commit?", repository, tag)
	}
	if err != nil {
		return "", fmt.Errorf("resolving %s:%s: %w", repository, tag, err)
	}
	return digest, nil
}

// StageFlux copies the bundle's flux/ tree from dir into stage/flux, following
// symlinks: a devbox profile is a tree of symlinks into the Nix store, which
// would otherwise be packaged as links.
func StageFlux(dir, stage string) error {
	src := filepath.Join(dir, FluxDir)
	if info, err := os.Stat(src); err != nil || !info.IsDir() {
		return fmt.Errorf("bundle %s has no %s/ directory to publish", dir, FluxDir)
	}
	return copyFollowingLinks(src, filepath.Join(stage, FluxDir), map[string]bool{})
}

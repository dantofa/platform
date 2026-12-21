// Package registry is the OCI registry adapter for components: it resolves tags
// and reads Flux artifacts with go-containerregistry, and publishes them with
// `flux push artifact`, so a component artifact has exactly the layout and
// annotations Flux itself produces. Implements component.Registry.
package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/dantofa/platform/internal/core/component"
)

// FluxContentMediaType is the layer media type of a Flux artifact: one gzipped
// tarball of the pushed directory.
const FluxContentMediaType = "application/vnd.cncf.flux.content.v1.tar+gzip"

// maxArtifactBytes bounds what Fetch extracts: a component's manifests are
// kilobytes, so anything near this is not a component artifact.
const maxArtifactBytes = 64 << 20

// Client implements component.Registry.
type Client struct {
	// Flux is the flux CLI binary Push runs; empty means "flux" on PATH.
	Flux string
}

var _ component.Registry = Client{}

func options(ctx context.Context, creds component.Credentials) []remote.Option {
	auth := remote.WithAuthFromKeychain(authn.DefaultKeychain)
	if creds.Password != "" {
		auth = remote.WithAuth(&authn.Basic{Username: username(creds), Password: creds.Password})
	}
	return []remote.Option{remote.WithContext(ctx), auth}
}

// username is the basic-auth user: registries such as ghcr.io ignore it for a
// token but require one.
func username(creds component.Credentials) string {
	if creds.Username != "" {
		return creds.Username
	}
	return "dctl"
}

// notPublished maps a registry's "no such manifest" to component.ErrNotPublished.
func notPublished(err error) error {
	var terr *transport.Error
	if errors.As(err, &terr) && terr.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %v", component.ErrNotPublished, err)
	}
	return err
}

// Digest resolves repository:tag to its manifest digest.
func (Client) Digest(ctx context.Context, repository, tag string, creds component.Credentials) (string, error) {
	ref, err := name.NewTag(repository + ":" + tag)
	if err != nil {
		return "", err
	}
	desc, err := remote.Head(ref, options(ctx, creds)...)
	if err != nil {
		return "", notPublished(err)
	}
	return desc.Digest.String(), nil
}

// Fetch extracts the Flux artifact repository@digest into dir. The registry
// client verifies the manifest and the layer against their digests as it reads.
func (Client) Fetch(ctx context.Context, repository, digest, dir string, creds component.Credentials) error {
	ref, err := name.NewDigest(repository + "@" + digest)
	if err != nil {
		return err
	}
	img, err := remote.Image(ref, options(ctx, creds)...)
	if err != nil {
		return notPublished(err)
	}
	layers, err := img.Layers()
	if err != nil {
		return err
	}
	if len(layers) != 1 {
		return fmt.Errorf("a Flux artifact has one layer, this has %d", len(layers))
	}
	mt, err := layers[0].MediaType()
	if err != nil {
		return err
	}
	if string(mt) != FluxContentMediaType {
		return fmt.Errorf("layer media type %q is not a Flux artifact's (%s)", mt, FluxContentMediaType)
	}
	rc, err := layers[0].Compressed()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	return extract(rc, dir)
}

// extract unpacks a gzipped tarball into dir: regular files and directories
// only, every path kept inside dir, the total size bounded.
func extract(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		clean := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if clean == "." {
			continue
		}
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("artifact entry %q leaves the artifact", h.Name)
		}
		target := filepath.Join(dir, filepath.FromSlash(clean))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			total += h.Size
			if total > maxArtifactBytes {
				return fmt.Errorf("artifact is larger than %d bytes: not a component", maxArtifactBytes)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := writeFile(target, tr, h.Size); err != nil {
				return err
			}
		default:
			// Links and devices have no place in a manifest tree; Flux pushes
			// with symlinks resolved.
			return fmt.Errorf("artifact entry %q is not a regular file or directory", h.Name)
		}
	}
}

func writeFile(target string, r io.Reader, size int64) error {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(f, r, size); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// pushOutput is `flux push artifact --output json`.
type pushOutput struct {
	Digest string `json:"digest"`
}

// Push publishes dir as the Flux artifact repository:tag with `flux push
// artifact`, symlinks resolved, and returns its digest. Credentials, when given,
// are passed through the environment of a private Docker config rather than on
// the command line, where any process listing would show them.
func (c Client) Push(ctx context.Context, repository, tag, dir, sourceURL, revision string, creds component.Credentials) (string, error) {
	flux := c.Flux
	if flux == "" {
		flux = "flux"
	}
	cmd := exec.CommandContext(ctx, flux, "push", "artifact", "oci://"+repository+":"+tag,
		"--path", dir, "--source", sourceURL, "--revision", revision,
		"--resolve-symlinks", "--output", "json")
	if creds.Password != "" {
		cfgDir, err := dockerConfig(repository, creds)
		if err != nil {
			return "", err
		}
		defer func() { _ = os.RemoveAll(cfgDir) }()
		cmd.Env = append(os.Environ(), "DOCKER_CONFIG="+cfgDir)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("%q is not installed or not on PATH", flux)
		}
		return "", fmt.Errorf("`flux push artifact` failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	// flux prints an empty object before the result on some versions; the last
	// JSON value is the push's.
	dec := json.NewDecoder(&stdout)
	var out pushOutput
	for {
		var v pushOutput
		if err := dec.Decode(&v); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", fmt.Errorf("reading `flux push artifact` output: %w", err)
		}
		if v.Digest != "" {
			out = v
		}
	}
	if out.Digest == "" {
		return "", errors.New("`flux push artifact` reported no digest")
	}
	return out.Digest, nil
}

// dockerConfig writes a private Docker config holding creds for repository's
// registry and returns its directory.
func dockerConfig(repository string, creds component.Credentials) (string, error) {
	ref, err := name.NewRepository(repository)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "dctl-docker-*")
	if err != nil {
		return "", err
	}
	cfg, err := json.Marshal(map[string]any{"auths": map[string]any{
		ref.RegistryStr(): map[string]string{"username": username(creds), "password": creds.Password},
	}})
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0o600)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

package local

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dantofa/platform/internal/core/component"
)

// ComponentPublisher publishes component bundles to a local cluster's registry,
// for `component install` on kind. Implements component.Publisher.
type ComponentPublisher struct {
	Client       LocalClusterAPI
	RegistryName string
	RegistryPort int
}

var _ component.Publisher = ComponentPublisher{}

// Publish pushes dir's flux/ tree as the artifact name, stamped with the
// component's own source and revision -- never the current directory's git
// provenance, which would name the leaf project (or fail outside a repository).
// The tree is copied first, following symlinks: a devbox profile is a tree of
// symlinks into the Nix store, which would otherwise be packaged as links.
func (p ComponentPublisher) Publish(ctx context.Context, name, dir, sourceURL, revision string) (component.Artifact, error) {
	src := filepath.Join(dir, component.FluxDir)
	if info, err := os.Stat(src); err != nil || !info.IsDir() {
		return component.Artifact{}, fmt.Errorf("bundle %s has no %s/ directory to publish", dir, component.FluxDir)
	}
	stage, err := os.MkdirTemp("", "dctl-component-*")
	if err != nil {
		return component.Artifact{}, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := copyFollowingLinks(src, filepath.Join(stage, component.FluxDir), map[string]bool{}); err != nil {
		return component.Artifact{}, err
	}
	if _, err := pushArtifact(ctx, p.Client, nil, name, DefaultArtifactTag, stage, sourceURL, revision, p.RegistryPort); err != nil {
		return component.Artifact{}, err
	}
	url, err := InClusterArtifactURL(ctx, p.Client, p.RegistryName, name)
	if err != nil {
		return component.Artifact{}, err
	}
	// Insecure: the in-cluster kind registry is plain HTTP.
	return component.Artifact{URL: url, Tag: DefaultArtifactTag, Insecure: true}, nil
}

// copyFollowingLinks copies the tree at src to dst, resolving every symlink to
// what it points at. visited holds the resolved directories on the current path,
// so a link cycle is an error rather than an endless copy.
func copyFollowingLinks(src, dst string, visited map[string]bool) error {
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	if visited[real] {
		return fmt.Errorf("symlink cycle at %s", src)
	}
	visited[real] = true
	defer delete(visited, real)

	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		info, err := os.Stat(from) // follows links
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			if err := copyFollowingLinks(from, to, visited); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFile(from, to); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	// 0644 whatever the source mode: Nix store files are read-only, and the
	// staged copy is removed after the push.
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

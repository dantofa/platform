package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o444); err != nil { // read-only, like the Nix store
		t.Fatal(err)
	}
}

// A bundle as a devbox profile presents it: a directory of symlinks into the
// store. The published tree must hold the files, not links, keep its flux/
// prefix, leave component.yaml out, and carry the manifest's provenance even
// where git is unavailable.
func TestComponentPublisherFollowsLinksAndUsesGivenProvenance(t *testing.T) {
	store, profile := t.TempDir(), t.TempDir()
	write(t, filepath.Join(store, "flux/auth/kustomization.yaml"), "resources: [cm.yaml]\n")
	write(t, filepath.Join(store, "flux/auth/cm.yaml"), "kind: ConfigMap\n")
	write(t, filepath.Join(store, "component.yaml"), "kind: Component\n")
	bundle := filepath.Join(profile, "dantofa-auth")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"flux", "component.yaml"} {
		if err := os.Symlink(filepath.Join(store, n), filepath.Join(bundle, n)); err != nil {
			t.Fatal(err)
		}
	}

	f := &fakeLocalAPI{gitErr: errors.New("fatal: not a git repository")}
	pub := ComponentPublisher{Client: f, RegistryName: DefaultRegistryName, RegistryPort: 5001}
	art, err := pub.Publish(context.Background(), "auth", bundle, "https://github.com/dantofa/auth", "0123abc")
	if err != nil {
		t.Fatal(err)
	}
	if f.pushedSrc != "https://github.com/dantofa/auth" || f.pushedRev != "0123abc" {
		t.Errorf("provenance %q %q, want the manifest's", f.pushedSrc, f.pushedRev)
	}
	want := map[string]string{
		"flux/auth/kustomization.yaml": "resources: [cm.yaml]\n",
		"flux/auth/cm.yaml":            "kind: ConfigMap\n",
	}
	if len(f.pushedTree) != len(want) {
		t.Errorf("pushed %v, want exactly %v", f.pushedTree, want)
	}
	for p, c := range want {
		if f.pushedTree[p] != c {
			t.Errorf("%s = %q, want %q", p, f.pushedTree[p], c)
		}
	}
	if f.pushedURL != "oci://localhost:5001/auth:latest" {
		t.Errorf("push url %q", f.pushedURL)
	}
	if art.URL != "oci://172.18.0.6:5000/auth" || art.Tag != "latest" || !art.Insecure {
		t.Errorf("artifact %+v", art)
	}
}

func TestComponentPublisherNeedsFluxDir(t *testing.T) {
	pub := ComponentPublisher{Client: &fakeLocalAPI{}, RegistryPort: 5001}
	if _, err := pub.Publish(context.Background(), "auth", t.TempDir(), "u", "r"); err == nil {
		t.Fatal("a bundle without flux/ must fail")
	}
}

func TestCopyFollowingLinksRefusesCycles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "a", "loop")); err != nil {
		t.Fatal(err)
	}
	if err := copyFollowingLinks(dir, filepath.Join(t.TempDir(), "out"), map[string]bool{}); err == nil {
		t.Fatal("a symlink cycle must fail, not recurse forever")
	}
}

// Both provenance flags given: git is never consulted.
func TestPushArtifactProvenanceOverrideSkipsGit(t *testing.T) {
	f := &fakeLocalAPI{gitErr: errors.New("fatal: not a git repository")}
	res, err := PushArtifact(context.Background(), f, nil, "auth", "latest", ".", 5001,
		Provenance{Source: "https://github.com/dantofa/auth", Revision: "main@sha1:abc"})
	if err != nil || res.Source != "https://github.com/dantofa/auth" || res.Revision != "main@sha1:abc" {
		t.Fatalf("got %+v, %v", res, err)
	}
	// Only one given: the other still comes from git.
	f2 := &fakeLocalAPI{}
	res, err = PushArtifact(context.Background(), f2, nil, "auth", "latest", ".", 5001, Provenance{Revision: "r1"})
	if err != nil || res.Source != "file:///repo" || res.Revision != "r1" {
		t.Fatalf("got %+v, %v", res, err)
	}
}

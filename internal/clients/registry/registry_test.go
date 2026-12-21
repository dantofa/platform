package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/dantofa/platform/internal/core/component"
)

type entry struct {
	name, body string
	typ        byte
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Size: int64(len(e.body))}
		if e.typ == tar.TypeDir {
			h.Mode, h.Size = 0o755, 0
		}
		if e.typ == tar.TypeSymlink {
			h.Linkname, h.Size = e.body, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// publish writes a Flux-shaped artifact (one content layer) to the test registry
// and returns its repository and digest.
func publish(t *testing.T, host, repo, tag string, mt types.MediaType, content []byte) string {
	t.Helper()
	img, err := mutate.AppendLayers(mutate.MediaType(empty.Image, types.OCIManifestSchema1), static.NewLayer(content, mt))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.NewTag(host + "/" + repo + ":" + tag)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d.String()
}

func testRegistry(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(ggcrregistry.New())
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func TestDigestAndFetch(t *testing.T) {
	ctx := context.Background()
	host := testRegistry(t)
	content := tarball(t,
		entry{name: "component.yaml", body: "kind: Component\n", typ: tar.TypeReg},
		entry{name: "flux/", typ: tar.TypeDir},
		entry{name: "flux/auth/kustomization.yaml", body: "resources: []\n", typ: tar.TypeReg},
	)
	want := publish(t, host, "dantofa/auth", "abc", FluxContentMediaType, content)
	repo := host + "/dantofa/auth"

	c := Client{}
	got, err := c.Digest(ctx, repo, "abc", component.Credentials{})
	if err != nil || got != want {
		t.Fatalf("Digest = %q, %v; want %q", got, err, want)
	}
	if _, err := c.Digest(ctx, repo, "missing", component.Credentials{}); !errors.Is(err, component.ErrNotPublished) {
		t.Errorf("a missing tag must be ErrNotPublished, got %v", err)
	}

	dir := t.TempDir()
	if err := c.Fetch(ctx, repo, want, dir, component.Credentials{}); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{
		"component.yaml": "kind: Component\n", "flux/auth/kustomization.yaml": "resources: []\n",
	} {
		b, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(b) != body {
			t.Errorf("%s = %q, %v", file, b, err)
		}
	}
}

func TestFetchRejects(t *testing.T) {
	ctx := context.Background()
	host := testRegistry(t)
	cases := map[string]struct {
		mt      types.MediaType
		content []byte
		want    string
	}{
		"not a Flux artifact": {types.DockerLayer, tarball(t), "media type"},
		"path traversal": {FluxContentMediaType, tarball(t,
			entry{name: "../escape.yaml", body: "x", typ: tar.TypeReg}), "leaves the artifact"},
		"symlink": {FluxContentMediaType, tarball(t,
			entry{name: "flux/link", body: "/etc/passwd", typ: tar.TypeSymlink}), "not a regular file"},
	}
	for n, c := range cases {
		digest := publish(t, host, "dantofa/bad", strings.ReplaceAll(n, " ", "-"), c.mt, c.content)
		err := Client{}.Fetch(ctx, host+"/dantofa/bad", digest, t.TempDir(), component.Credentials{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q", n, err, c.want)
		}
	}
}

// fakeFlux writes a stand-in flux binary that records its arguments and Docker
// config, then prints what `flux push artifact --output json` does (an empty
// object first, as some versions emit).
func fakeFlux(t *testing.T) (bin, record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record")
	bin = filepath.Join(dir, "flux")
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + record + `"
if [ -n "$DOCKER_CONFIG" ]; then cat "$DOCKER_CONFIG/config.json" >> "` + record + `"; fi
printf '{}{"repository":"r","tag":"t","digest":"sha256:feed"}\n'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, record
}

func TestPushRunsFluxAndReadsTheDigest(t *testing.T) {
	bin, record := fakeFlux(t)
	digest, err := Client{Flux: bin}.Push(context.Background(), "ghcr.io/dantofa/auth", "abc", "/stage",
		"https://github.com/dantofa/auth", "abc", component.Credentials{Username: "bot", Password: "s3cret"})
	if err != nil || digest != "sha256:feed" {
		t.Fatalf("Push = %q, %v", digest, err)
	}
	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"oci://ghcr.io/dantofa/auth:abc", "--resolve-symlinks", "--output\njson",
		`"ghcr.io":{"password":"s3cret","username":"bot"}`,
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("flux was not given %q:\n%s", want, got)
		}
	}
	args, _, _ := strings.Cut(string(got), "{")
	if strings.Contains(args, "s3cret") {
		t.Error("the token must not be on flux's command line")
	}
}

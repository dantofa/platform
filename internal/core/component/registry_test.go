package component

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

// fakeRegistry is an in-memory Registry: Push snapshots the staged tree, Fetch
// writes it back out.
type fakeRegistry struct {
	tags      map[string]string            // repository:tag -> digest
	artifacts map[string]map[string][]byte // repository@digest -> files
	pushed    struct{ repository, tag, sourceURL, revision string }
	creds     Credentials
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{tags: map[string]string{}, artifacts: map[string]map[string][]byte{}}
}

func (r *fakeRegistry) Digest(_ context.Context, repository, tag string, creds Credentials) (string, error) {
	r.creds = creds
	d, ok := r.tags[repository+":"+tag]
	if !ok {
		return "", ErrNotPublished
	}
	return d, nil
}

func (r *fakeRegistry) Fetch(_ context.Context, repository, digest, dir string, creds Credentials) error {
	r.creds = creds
	files, ok := r.artifacts[repository+"@"+digest]
	if !ok {
		return ErrNotPublished
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (r *fakeRegistry) Push(_ context.Context, repository, tag, dir, sourceURL, revision string, creds Credentials) (string, error) {
	r.creds = creds
	r.pushed.repository, r.pushed.tag, r.pushed.sourceURL, r.pushed.revision = repository, tag, sourceURL, revision
	files := map[string][]byte{}
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b, err := os.ReadFile(p)
		files[rel] = b
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", rel, b)
		return err
	})
	if err != nil {
		return "", err
	}
	digest := fmt.Sprintf("sha256:%x", h.Sum(nil))
	r.tags[repository+":"+tag] = digest
	r.artifacts[repository+"@"+digest] = files
	return digest, nil
}

// bundleDir writes a full bundle (manifest plus a flux/ tree) and returns its
// directory.
func bundleDir(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "flux", "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		ManifestFile:                   manifest,
		"flux/auth/kustomization.yaml": "resources: [namespace.yaml]\n",
		"flux/auth/namespace.yaml":     "kind: Namespace\n",
		"README.md":                    "not published\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestParseReference(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	ok := map[string]Reference{
		"ghcr.io/dantofa/auth":                   {Repository: "ghcr.io/dantofa/auth"},
		"oci://ghcr.io/dantofa/auth:" + sha:      {Repository: "ghcr.io/dantofa/auth", Tag: sha},
		"oci://ghcr.io/dantofa/auth@" + digest:   {Repository: "ghcr.io/dantofa/auth", Digest: digest},
		"localhost:5001/auth:v1@" + digest:       {Repository: "localhost:5001/auth", Tag: "v1", Digest: digest},
		"registry.example.com:443/team/sub/auth": {Repository: "registry.example.com:443/team/sub/auth"},
	}
	for in, want := range ok {
		got, err := ParseReference(in)
		if err != nil || got != want {
			t.Errorf("ParseReference(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"auth", "ghcr.io", "ghcr.io/Dantofa/auth", "ghcr.io/dantofa/auth@sha256:abc",
		"https://ghcr.io/dantofa/auth", "ghcr.io/dantofa/auth:bad tag",
	} {
		if _, err := ParseReference(bad); err == nil {
			t.Errorf("ParseReference(%q) must fail", bad)
		}
	}
}

func TestValidateOCI(t *testing.T) {
	cases := map[string]string{
		"ghcr.io/dantofa/auth:" + sha:   "always the revision",
		"oci://ghcr.io/dantofa/auth":    "without the oci:// scheme",
		"ghcr.io/dantofa/auth@sha256:1": "sha256:<64",
	}
	for oci, want := range cases {
		y := strings.Replace(manifestYAML, "revision: "+sha, "revision: "+sha+"\n    oci: "+oci, 1)
		m, err := Parse([]byte(y))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("oci %q: want an error containing %q, got %v", oci, want, err)
		}
	}
	y := strings.Replace(manifestYAML, "revision: "+sha, "revision: "+sha+"\n    oci: ghcr.io/dantofa/auth", 1)
	mustParse(t, y)
}

func TestPublishStampsTheManifestAndPushesTheTree(t *testing.T) {
	dir := bundleDir(t, strings.Replace(manifestYAML, "revision: "+sha, `revision: "<self.rev>"`, 1))
	reg := newFakeRegistry()
	commit := strings.Repeat("c", 40)
	res, err := Publish(context.Background(), reg, dir, PublishOptions{
		Repository: "ghcr.io/dantofa/auth", Revision: commit, SourceURL: "https://github.com/dantofa/auth",
		Creds: Credentials{Password: "t"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Tag != commit || res.Ref != "ghcr.io/dantofa/auth@"+res.Digest || reg.pushed.revision != commit ||
		reg.pushed.sourceURL != "https://github.com/dantofa/auth" || reg.creds.Password != "t" {
		t.Fatalf("result %+v, pushed %+v", res, reg.pushed)
	}
	files := reg.artifacts["ghcr.io/dantofa/auth@"+res.Digest]
	if _, ok := files["README.md"]; ok {
		t.Error("only flux/ and the manifest are published")
	}
	if _, ok := files[filepath.Join("flux", "auth", "namespace.yaml")]; !ok {
		t.Errorf("flux/ tree missing: %v", files)
	}
	m, err := Parse(files[ManifestFile])
	if err != nil {
		t.Fatal(err)
	}
	if m.Spec.Source.Revision != commit || m.Spec.Source.OCI != "ghcr.io/dantofa/auth" {
		t.Fatalf("published manifest not stamped: %+v", m.Spec.Source)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("published manifest must stay valid: %v", err)
	}
}

func TestPublishRefuses(t *testing.T) {
	dir := bundleDir(t, manifestYAML)
	cases := map[string]struct {
		opts PublishOptions
		want string
	}{
		"no repository":     {PublishOptions{}, "--repository"},
		"tagged repository": {PublishOptions{Repository: "ghcr.io/dantofa/auth:v1"}, "repository alone"},
		"not a commit":      {PublishOptions{Repository: "ghcr.io/dantofa/auth", Revision: "dirty-abc"}, "not a full commit"},
		"not a repository":  {PublishOptions{Repository: "auth"}, "not a registry repository"},
	}
	for name, c := range cases {
		if _, err := Publish(context.Background(), newFakeRegistry(), dir, c.opts); err == nil ||
			!strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want an error containing %q, got %v", name, c.want, err)
		}
	}
}

func TestLoadRemoteResolvesAndPinsTheDigest(t *testing.T) {
	reg := newFakeRegistry()
	pub, err := Publish(context.Background(), reg, bundleDir(t, manifestYAML),
		PublishOptions{Repository: "ghcr.io/dantofa/auth"})
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"oci://ghcr.io/dantofa/auth:" + sha, "oci://" + pub.Ref} {
		b, err := LoadRemote(context.Background(), reg, arg, Credentials{})
		if err != nil {
			t.Fatal(err)
		}
		want := Reference{Repository: "ghcr.io/dantofa/auth", Digest: pub.Digest}
		if b.Remote == nil || *b.Remote != want || b.Dir != "" || b.Manifest.Metadata.Name != "auth" {
			t.Fatalf("%s: got %+v", arg, b)
		}
	}
	if _, err := LoadRemote(context.Background(), reg, "oci://ghcr.io/dantofa/auth:"+strings.Repeat("d", 40), Credentials{}); err == nil ||
		!strings.Contains(err.Error(), "publish-component") {
		t.Fatalf("an unpublished tag must say so, got %v", err)
	}
	if _, err := LoadRemote(context.Background(), reg, "oci://ghcr.io/dantofa/auth", Credentials{}); err == nil {
		t.Fatal("a bare repository names no artifact")
	}
}

func TestInstallRemoteUsesTheVerifiedArtifactOnAnyCluster(t *testing.T) {
	reg := newFakeRegistry()
	if _, err := Publish(context.Background(), reg, bundleDir(t, manifestYAML),
		PublishOptions{Repository: "ghcr.io/dantofa/auth"}); err != nil {
		t.Fatal(err)
	}
	b, err := LoadRemote(context.Background(), reg, "oci://ghcr.io/dantofa/auth:"+sha, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{fluxcore.ClusterTypeLocal, fluxcore.ClusterTypeDOKS} {
		cl, pub := newFakeCluster(typ), &fakePublisher{}
		res, err := Install(context.Background(), cl, pub, b, InstallOptions{Env: noEnv, Registry: reg})
		if err != nil {
			t.Fatal(err)
		}
		if pub.name != "" {
			t.Errorf("%s: a registry bundle must not be pushed locally", typ)
		}
		src := cl.sources["OCIRepository/auth"]
		if src.URL != "oci://ghcr.io/dantofa/auth" || src.Digest != b.Remote.Digest || src.Insecure ||
			src.Verify == nil || src.Verify.Subject != SignerSubject || src.SecretRef != "" {
			t.Fatalf("%s: source %+v", typ, src)
		}
		if res.Digest != b.Remote.Digest || cl.applied[0].Path != "./flux/auth" {
			t.Fatalf("%s: result %+v, root %+v", typ, res, cl.applied[0])
		}
	}
}

func TestInstallDOKSPrefersTheRegistry(t *testing.T) {
	reg := newFakeRegistry()
	y := strings.Replace(manifestYAML, "revision: "+sha, "revision: "+sha+"\n    oci: ghcr.io/dantofa/auth", 1)
	pub, err := Publish(context.Background(), reg, bundleDir(t, y), PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	m := mustParse(t, y)
	m.Spec.Source.Path = "components/auth"
	cl := newFakeCluster(fluxcore.ClusterTypeDOKS)
	// The component was on git before: moving to the registry removes that source.
	cl.srcMeta["GitRepository/auth"] = map[string]string{LabelComponent: "auth"}
	_, err = Install(context.Background(), cl, nil, Bundle{Dir: "/profile/auth", Manifest: m}, InstallOptions{
		Env: noEnv, Registry: reg, Creds: Credentials{Username: "bot", Password: "tok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	src := cl.sources["OCIRepository/auth"]
	if src.Digest != pub.Digest || src.Verify == nil || src.SecretRef != "auth-auth" {
		t.Fatalf("source %+v", src)
	}
	if cl.secrets["auth-auth"] == nil {
		t.Error("--token must mint the pull secret")
	}
	if p := cl.applied[0].Path; p != "./flux/auth" {
		t.Fatalf("a registry root's path is the bundle's, got %q", p)
	}
	if !strings.Contains(strings.Join(cl.deleted, ","), "GitRepository/auth") {
		t.Fatalf("the stale git source must go: %v", cl.deleted)
	}

	// Not published yet: refused by name, nothing written.
	m.Spec.Source.Revision = strings.Repeat("e", 40)
	cl = newFakeCluster(fluxcore.ClusterTypeDOKS)
	_, err = Install(context.Background(), cl, nil, Bundle{Manifest: m}, InstallOptions{Env: noEnv, Registry: reg})
	if err == nil || !strings.Contains(err.Error(), "is not published") || len(cl.sources) != 0 {
		t.Fatalf("want an unpublished revision refused, got %v (%v)", err, cl.sources)
	}

	// Kind keeps publishing the bundle locally.
	cl, local := newFakeCluster(fluxcore.ClusterTypeLocal), &fakePublisher{}
	if _, err := Install(context.Background(), cl, local, Bundle{Dir: "/profile/auth", Manifest: mustParse(t, y)},
		InstallOptions{Env: noEnv, Registry: reg}); err != nil {
		t.Fatal(err)
	}
	if local.name != "auth" || cl.sources["OCIRepository/auth"].Verify != nil {
		t.Fatalf("kind must push the bundle, got %+v", cl.sources)
	}
}

func TestInstallIgnoresATokenOffTheRegistry(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeDOKS)
	_, err := Install(context.Background(), cl, nil, Bundle{Manifest: mustParse(t, manifestYAML)},
		InstallOptions{Env: noEnv, Registry: newFakeRegistry(), Creds: Credentials{Password: "tok"}})
	if err != nil {
		t.Fatal(err)
	}
	if src := cl.sources["GitRepository/auth"]; src.SecretRef != "" || len(cl.secrets) != 0 {
		t.Fatalf("a git source must stay anonymous: %+v", src)
	}
}

// The workflow verifies what it signed against the identity Flux will match on
// install: the two must not drift apart.
func TestPublishWorkflowVerifiesTheSignerIdentity(t *testing.T) {
	wf, err := os.ReadFile("../../../.github/workflows/publish-component.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, re := range []string{SignerIssuer, SignerSubject} {
		if !strings.Contains(string(wf), "'"+re+"'") {
			t.Errorf("publish-component.yml does not verify against %s", re)
		}
	}
}

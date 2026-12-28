package component

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

// manifestYAML is auth's draft manifest from the issue, at a fixed revision.
const manifestYAML = `
apiVersion: dantofa.dev/v1alpha1
kind: Component
metadata:
  name: auth
spec:
  source:
    url: https://github.com/dantofa/auth
    revision: ` + sha + `
  requires:
    platform: ">=2026.12.20"
    layers: [ingress, eso-config, kro]
  settings:
    - name: auth_instance
      env: AUTH_INSTANCE
      pattern: '^[A-Za-z0-9][A-Za-z0-9 ._-]*$'
    - name: auth_org
      env: AUTH_ORG
      pattern: '^[A-Za-z0-9][A-Za-z0-9 ._-]*$'
  roots:
    - name: auth
      path: ./flux/auth
      interval: 10m
      retryInterval: 1m
      timeout: 20m
      substitute: true
`

func mustParse(t *testing.T, y string) Manifest {
	t.Helper()
	m, err := Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseValidManifest(t *testing.T) {
	m := mustParse(t, manifestYAML)
	r := m.Spec.Roots[0]
	if r.Timeout.Duration != 20*time.Minute || r.RetryInterval.Duration != time.Minute || !r.Substitute {
		t.Fatalf("root decoded wrong: %+v", r)
	}
}

func TestParseRejectsUnknownFields(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(manifestYAML, "substitute: true", "substitude: true", 1)))
	if err == nil || !strings.Contains(err.Error(), "substitude") {
		t.Fatalf("a misspelt key must fail parsing, got %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"platform root as name":    {"name: auth\n", "name: cluster\n", "platform root"},
		"platform root as root":    {"- name: auth\n      path", "- name: ingress\n      path", "platform root"},
		"bad name":                 {"name: auth\n", "name: Auth_X\n", "DNS label"},
		"unanchored pattern":       {"'^[A-Za-z0-9][A-Za-z0-9 ._-]*$'\n    - name: auth_org", "'[a-z]+'\n    - name: auth_org", "anchored"},
		"setting shadows var":      {"name: auth_instance", "name: base_domain", "shadows"},
		"bad platform requirement": {`">=2026.12.20"`, `"2026.12.20"`, ">=YYYY.MM.DD"},
		"path escapes bundle":      {"path: ./flux/auth", "path: ./../etc", "start with ./"},
		"absolute path":            {"path: ./flux/auth", "path: /flux/auth", "start with ./"},
		"missing revision":         {"revision: " + sha, "revision: \"\"", "revision is required"},
		"settings never applied":   {"substitute: true", "substitute: false", "no root sets substitute"},
		"wrong kind":               {"kind: Component", "kind: Thing", "apiVersion/kind"},
		"unquoted numeric sha":     {"revision: " + sha, "revision: 0000000000000000000000000000000000000000", "quote it"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			y := strings.Replace(manifestYAML, c.from, c.to, 1)
			if y == manifestYAML {
				t.Fatalf("replacement %q did not apply", c.from)
			}
			m, err := Parse([]byte(y))
			if err != nil {
				t.Fatal(err)
			}
			err = m.Validate()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestResolveSettingsPrecedence(t *testing.T) {
	m := mustParse(t, manifestYAML)
	env := map[string]string{"AUTH_INSTANCE": "From Env", "AUTH_ORG": "env-org"}
	got, err := ResolveSettings(m, SettingsInput{
		Set:      map[string]string{"auth_org": "Set Org"},
		Env:      func(k string) string { return env[k] },
		Existing: map[string]string{"auth_instance": "old", "auth_org": "old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// --set beats env beats existing; a value with spaces is fine.
	if got["auth_org"] != "Set Org" || got["auth_instance"] != "From Env" {
		t.Fatalf("got %v", got)
	}
}

// A re-install with neither --set nor env keeps what is installed, and only
// --unset clears it.
func TestResolveSettingsKeepsExistingUntilUnset(t *testing.T) {
	m := mustParse(t, manifestYAML)
	existing := map[string]string{"auth_instance": "Dantofa", "auth_org": "dantofa"}
	got, err := ResolveSettings(m, SettingsInput{Env: func(string) string { return "" }, Existing: existing})
	if err != nil || got["auth_instance"] != "Dantofa" || got["auth_org"] != "dantofa" {
		t.Fatalf("got %v, %v", got, err)
	}
	got, err = ResolveSettings(m, SettingsInput{Unset: []string{"auth_org"}, Existing: existing})
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := got["auth_org"]; kept || got["auth_instance"] != "Dantofa" {
		t.Fatalf("--unset must clear only auth_org, got %v", got)
	}
}

func TestResolveSettingsRejects(t *testing.T) {
	m := mustParse(t, manifestYAML)
	cases := map[string]SettingsInput{
		"pattern mismatch": {Set: map[string]string{"auth_org": "-leading-dash"}},
		"line break":       {Set: map[string]string{"auth_org": "two\nlines"}},
		"yaml breaker":     {Set: map[string]string{"auth_org": "a: b"}},
		"unknown --set":    {Set: map[string]string{"nope": "x"}},
		"unknown --unset":  {Unset: []string{"nope"}},
		"set and unset":    {Set: map[string]string{"auth_org": "x"}, Unset: []string{"auth_org"}},
		"stale existing":   {Existing: map[string]string{"auth_org": "no longer: valid"}},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ResolveSettings(m, in); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestCheckPlatform(t *testing.T) {
	cases := []struct {
		req, have string
		ok, warn  bool
	}{
		{">=2026.12.20", "2026.12.20+g39b0c0e", true, false},
		{">=2026.12.20", "2026.12.21+gabc-dirty", true, false},
		{">=2026.12.20", "2026.12.19+gabc", false, false},
		{">=2026.12.20", "", false, false}, // bootstrapped before platform_version existed
		{">=2026.12.20", "dev", true, true},
		{">=2026.12.20", "garbage", false, false},
		{"", "", true, false},
	}
	for _, c := range cases {
		warn, err := CheckPlatform(c.req, c.have)
		if (err == nil) != c.ok || (warn != "") != c.warn {
			t.Errorf("CheckPlatform(%q, %q) = %q, %v", c.req, c.have, warn, err)
		}
	}
	if _, err := CheckPlatform(">=2026.12.20", ""); err == nil || !strings.Contains(err.Error(), "re-run bootstrap") {
		t.Errorf("a missing version must say to re-run bootstrap, got %v", err)
	}
}

func bundle(name string, requires ...string) Bundle {
	return Bundle{Manifest: Manifest{
		Metadata: Metadata{Name: name},
		Spec:     Spec{Requires: Requires{Components: requires}},
	}}
}

func names(bs []Bundle) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.Manifest.Metadata.Name
	}
	return out
}

func TestOrder(t *testing.T) {
	got, err := Order([]Bundle{bundle("c", "b"), bundle("b", "a"), bundle("a"), bundle("z")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b", "c", "z"}; !slices.Equal(names(got), want) {
		t.Fatalf("got %v, want %v", names(got), want)
	}
	// A requirement already on the cluster needs no bundle.
	if _, err := Order([]Bundle{bundle("b", "a")}, map[string]bool{"a": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := Order([]Bundle{bundle("b", "a")}, nil); err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("an unknown requirement must fail naming it, got %v", err)
	}
	if _, err := Order([]Bundle{bundle("a", "b"), bundle("b", "a"), bundle("c")}, nil); err == nil ||
		!strings.Contains(err.Error(), "cycle: a, b") {
		t.Fatalf("a cycle must fail naming its members, got %v", err)
	}
}

// fakeCluster is an in-memory Cluster.
type fakeCluster struct {
	vars    map[string]string
	roots   map[string]RootState
	applied []fluxcore.ReconcileRoot
	sources map[string]fluxcore.SourceSpec // by kind/name
	srcMeta map[string]map[string]string   // labels by kind/name
	deleted []string
	// revision is what every source serves; applied roots record it as their
	// LastAppliedRevision unless stale is set (Flux has not caught up yet).
	revision string
	stale    bool
	secrets  map[string][]byte
}

func newFakeCluster(clusterType string) *fakeCluster {
	return &fakeCluster{
		vars: map[string]string{
			fluxcore.VarClusterType: clusterType, fluxcore.VarPlatformVersion: "2026.12.21+gabc",
		},
		roots: map[string]RootState{
			"ingress": {Name: "ingress", Ready: true}, "eso-config": {Name: "eso-config", Ready: true},
			"kro": {Name: "kro", Ready: true},
		},
		sources: map[string]fluxcore.SourceSpec{},
		srcMeta: map[string]map[string]string{},
		secrets: map[string][]byte{},
	}
}

func (f *fakeCluster) SecretExists(_ context.Context, _, name string) (bool, error) {
	_, ok := f.secrets[name]
	return ok, nil
}

func (f *fakeCluster) ApplySecret(_ context.Context, _, name string, _ map[string][]byte, _ map[string]string) error {
	f.secrets[name] = []byte("opaque")
	return nil
}

func (f *fakeCluster) ApplyDockerConfigSecret(_ context.Context, _, name string, config []byte) error {
	f.secrets[name] = config
	return nil
}

func (f *fakeCluster) ClusterVars(context.Context) (map[string]string, bool, error) {
	return f.vars, f.vars != nil, nil
}

func (f *fakeCluster) Kustomization(_ context.Context, name string) (RootState, bool, error) {
	st, ok := f.roots[name]
	return st, ok, nil
}

func (f *fakeCluster) ComponentRoots(context.Context) ([]RootState, error) {
	var out []RootState
	for _, r := range f.roots {
		if r.Labels[LabelComponent] != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeCluster) SourceLabels(_ context.Context, typ fluxcore.SourceType, name string) (map[string]string, bool, error) {
	labels, ok := f.srcMeta[typ.FluxKind()+"/"+name]
	return labels, ok, nil
}

func (f *fakeCluster) SuspendKustomization(_ context.Context, name string) error {
	f.deleted = append(f.deleted, "suspend:"+name)
	return nil
}

func (f *fakeCluster) ApplyReconcileRoot(_ context.Context, r fluxcore.ReconcileRoot) error {
	f.applied = append(f.applied, r)
	applied := f.revision
	if f.stale {
		applied = "previous"
	}
	f.roots[r.Name] = RootState{
		Name: r.Name, Labels: r.Labels, Annotations: r.Annotations, Vars: r.Vars,
		SourceKind: r.SourceKind, SourceName: r.SourceName, Ready: true, LastAppliedRevision: applied,
	}
	return nil
}

func (f *fakeCluster) ApplyConfigMap(context.Context, string, string, map[string]string) error {
	return nil
}

func (f *fakeCluster) SourceReady(context.Context, fluxcore.SourceType, string) (bool, string, error) {
	return true, "", nil
}

func (f *fakeCluster) createSource(spec fluxcore.SourceSpec) {
	key := spec.Type.FluxKind() + "/" + spec.Name
	f.sources[key] = spec
	f.srcMeta[key] = spec.Labels
}

func (f *fakeCluster) CreateGitSource(_ context.Context, spec fluxcore.SourceSpec) error {
	f.createSource(spec)
	return nil
}

func (f *fakeCluster) CreateOCISource(_ context.Context, spec fluxcore.SourceSpec) error {
	f.createSource(spec)
	return nil
}

func (f *fakeCluster) DeleteGitSource(_ context.Context, name string) error {
	f.deleted = append(f.deleted, "GitRepository/"+name)
	return nil
}

func (f *fakeCluster) DeleteOCISource(_ context.Context, name string) error {
	f.deleted = append(f.deleted, "OCIRepository/"+name)
	return nil
}

func (f *fakeCluster) DeleteKustomization(_ context.Context, name string) error {
	f.deleted = append(f.deleted, "Kustomization/"+name)
	delete(f.roots, name)
	return nil
}

func (f *fakeCluster) RequestOCISourceReconcile(context.Context, string, string) error { return nil }

func (f *fakeCluster) SourceRevision(context.Context, fluxcore.SourceType, string) (string, error) {
	return f.revision, nil
}

func (f *fakeCluster) OCISourceReconciled(context.Context, string, string) (bool, string, error) {
	return true, "", nil
}

// fakePublisher records what it was asked to publish.
type fakePublisher struct{ name, dir, url, rev string }

func (p *fakePublisher) Publish(_ context.Context, name, dir, url, rev string) (Artifact, error) {
	p.name, p.dir, p.url, p.rev = name, dir, url, rev
	return Artifact{URL: "oci://10.0.0.1:5000/" + name, Tag: "latest", Insecure: true}, nil
}

func noEnv(string) string { return "" }

func TestInstallLocalPublishesWithManifestProvenance(t *testing.T) {
	cl, pub := newFakeCluster(fluxcore.ClusterTypeLocal), &fakePublisher{}
	b := Bundle{Dir: "/profile/dantofa-auth", Manifest: mustParse(t, manifestYAML)}
	res, err := Install(context.Background(), cl, pub, b, InstallOptions{
		Set: map[string]string{"auth_org": "Dantofa Org"}, Env: noEnv,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Provenance comes from the manifest, not the current directory.
	if pub.url != "https://github.com/dantofa/auth" || pub.rev != sha || pub.dir != "/profile/dantofa-auth" {
		t.Fatalf("published with %+v", pub)
	}
	src := cl.sources["OCIRepository/auth"]
	if !src.Insecure || src.Labels[LabelComponent] != "auth" {
		t.Fatalf("source %+v", src)
	}
	root := cl.applied[0]
	if root.Path != "./flux/auth" || root.SourceKind != "OCIRepository" || root.Timeout != 20*time.Minute ||
		root.RetryInterval != time.Minute || !root.Substitute || root.Vars["auth_org"] != "Dantofa Org" {
		t.Fatalf("root %+v", root)
	}
	if !slices.Equal(root.DependsOn, []string{"ingress", "eso-config", "kro"}) {
		t.Fatalf("dependsOn %v", root.DependsOn)
	}
	if root.Labels[LabelComponent] != "auth" || root.Annotations[AnnotationRevision] != sha {
		t.Fatalf("metadata %v %v", root.Labels, root.Annotations)
	}
	if res.SourceKind != "OCIRepository" || !slices.Equal(res.Settings, []string{"auth_org"}) {
		t.Fatalf("result %+v", res)
	}
}

// The heart of settings retention: the second install passes nothing and must
// write the same values back.
func TestReinstallKeepsSettings(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	b := Bundle{Dir: "/b", Manifest: mustParse(t, manifestYAML)}
	first := InstallOptions{Set: map[string]string{"auth_org": "dantofa", "auth_instance": "Dantofa"}, Env: noEnv}
	if _, err := Install(context.Background(), cl, &fakePublisher{}, b, first); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(context.Background(), cl, &fakePublisher{}, b, InstallOptions{Env: noEnv}); err != nil {
		t.Fatal(err)
	}
	vars := cl.applied[len(cl.applied)-1].Vars
	if vars["auth_org"] != "dantofa" || vars["auth_instance"] != "Dantofa" {
		t.Fatalf("re-install dropped settings: %v", vars)
	}
}

func TestInstallDOKSPinsCommit(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeDOKS)
	m := mustParse(t, manifestYAML)
	m.Spec.Source.Path = "components/auth"
	_, err := Install(context.Background(), cl, nil, Bundle{Manifest: m}, InstallOptions{Env: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	src := cl.sources["GitRepository/auth"]
	if src.Commit != sha || src.URL != "https://github.com/dantofa/auth" {
		t.Fatalf("source %+v", src)
	}
	if p := cl.applied[0].Path; p != "./components/auth/flux/auth" {
		t.Fatalf("a git root's path must be inside the repository, got %q", p)
	}
}

func TestInstallDOKSRefusesDirtyRevision(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeDOKS)
	m := mustParse(t, strings.Replace(manifestYAML, sha, "dirty-"+sha[:7], 1))
	_, err := Install(context.Background(), cl, nil, Bundle{Manifest: m}, InstallOptions{Env: noEnv})
	if err == nil || !strings.Contains(err.Error(), "not a commit") {
		t.Fatalf("want a dirty revision refused, got %v", err)
	}
	if len(cl.sources) != 0 || len(cl.applied) != 0 {
		t.Fatal("nothing may be written for a refused revision")
	}
}

func TestInstallFailsNamingMissingLayers(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	delete(cl.roots, "kro")
	delete(cl.roots, "eso-config")
	_, err := Install(context.Background(), cl, &fakePublisher{}, Bundle{Manifest: mustParse(t, manifestYAML)},
		InstallOptions{Env: noEnv})
	if err == nil || !strings.Contains(err.Error(), "eso-config, kro") || !strings.Contains(err.Error(), ">=2026.12.20") {
		t.Fatalf("want the missing layers and the platform to move to, got %v", err)
	}
}

func TestInstallFailsOnOldOrUnversionedPlatform(t *testing.T) {
	for _, v := range []string{"2026.12.01+gabc", ""} {
		cl := newFakeCluster(fluxcore.ClusterTypeLocal)
		cl.vars[fluxcore.VarPlatformVersion] = v
		if _, err := Install(context.Background(), cl, &fakePublisher{}, Bundle{Manifest: mustParse(t, manifestYAML)},
			InstallOptions{Env: noEnv}); err == nil {
			t.Errorf("platform %q must fail requires.platform", v)
		}
	}
}

func TestInstallRefusesToTakeOverAForeignRoot(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	cl.roots["auth"] = RootState{Name: "auth"} // a leaf's own root, unlabelled
	_, err := Install(context.Background(), cl, &fakePublisher{}, Bundle{Manifest: mustParse(t, manifestYAML)},
		InstallOptions{Env: noEnv})
	if err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("got %v", err)
	}
}

func TestInstallRequiresComponents(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	m := mustParse(t, manifestYAML)
	m.Spec.Requires.Components = []string{"monitoring"}
	_, err := Install(context.Background(), cl, &fakePublisher{}, Bundle{Manifest: m}, InstallOptions{Env: noEnv})
	if err == nil || !strings.Contains(err.Error(), `"monitoring", which is not installed`) {
		t.Fatalf("got %v", err)
	}
	// Installed, its roots join the default dependsOn and the requires annotation.
	cl.roots["monitoring"] = RootState{Name: "monitoring", Labels: map[string]string{LabelComponent: "monitoring"}}
	if _, err := Install(context.Background(), cl, &fakePublisher{}, Bundle{Manifest: m}, InstallOptions{Env: noEnv}); err != nil {
		t.Fatal(err)
	}
	root := cl.applied[0]
	if !slices.Contains(root.DependsOn, "monitoring") || root.Annotations[AnnotationRequires] != "monitoring" {
		t.Fatalf("root %+v", root)
	}
}

func TestInstallAllRejectsSet(t *testing.T) {
	_, err := InstallAll(context.Background(), newFakeCluster(fluxcore.ClusterTypeLocal), &fakePublisher{}, nil,
		InstallOptions{Set: map[string]string{"x": "y"}})
	if err == nil {
		t.Fatal("--set with --all is ambiguous and must be refused")
	}
}

func TestWaitRootsReportsUnready(t *testing.T) {
	old := waitInterval
	waitInterval = time.Millisecond
	t.Cleanup(func() { waitInterval = old })
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	cl.roots["auth"] = RootState{Name: "auth", Message: "health check failed"}
	err := waitRoots(context.Background(), cl, []string{"auth"}, "", 10*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "health check failed") {
		t.Fatalf("got %v", err)
	}
}

// A root still Ready for the previous artifact is not done: --wait must hold
// out for the revision the source now serves.
func TestInstallWaitsForTheNewRevision(t *testing.T) {
	old := waitInterval
	waitInterval = time.Millisecond
	t.Cleanup(func() { waitInterval = old })
	b := Bundle{Manifest: mustParse(t, manifestYAML)}

	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	cl.revision, cl.stale = "latest@sha256:new", true
	_, err := Install(context.Background(), cl, &fakePublisher{}, b, InstallOptions{Env: noEnv, Wait: true, Timeout: 20 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "has not applied latest@sha256:new") {
		t.Fatalf("got %v", err)
	}

	cl = newFakeCluster(fluxcore.ClusterTypeLocal)
	cl.revision = "latest@sha256:new"
	res, err := Install(context.Background(), cl, &fakePublisher{}, b, InstallOptions{Env: noEnv, Wait: true, Timeout: time.Second})
	if err != nil || !res.Ready {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func installed(cl *fakeCluster, name, rev string, requires ...string) {
	ann := map[string]string{AnnotationRevision: rev}
	if len(requires) > 0 {
		ann[AnnotationRequires] = strings.Join(requires, ",")
	}
	cl.roots[name] = RootState{
		Name: name, Labels: map[string]string{LabelComponent: name}, Annotations: ann,
		SourceKind: "OCIRepository", SourceName: name, Ready: true,
	}
	cl.srcMeta["OCIRepository/"+name] = map[string]string{LabelComponent: name}
}

func TestListFlagsOutdated(t *testing.T) {
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	installed(cl, "a", "rev1")
	installed(cl, "b", "rev2", "a")
	got, err := List(context.Background(), cl, []Bundle{{Manifest: Manifest{
		Metadata: Metadata{Name: "a"}, Spec: Spec{Source: Source{Revision: "rev9"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Component != "a" || !got[0].Outdated || got[1].Outdated ||
		!slices.Equal(got[1].Requires, []string{"a"}) {
		t.Fatalf("got %+v", got)
	}
}

func TestUninstallGuards(t *testing.T) {
	ctx := context.Background()
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	installed(cl, "a", "rev1")
	installed(cl, "b", "rev2", "a")

	if _, err := Uninstall(ctx, cl, "b", UninstallOptions{}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("uninstall without --yes must refuse, got %v", err)
	}
	if _, err := Uninstall(ctx, cl, "a", UninstallOptions{Yes: true}); err == nil || !strings.Contains(err.Error(), "required by b") {
		t.Fatalf("a required component must not be uninstalled, got %v", err)
	}
	if _, err := Uninstall(ctx, cl, "ghost", UninstallOptions{Yes: true}); err == nil {
		t.Fatal("uninstalling what is not installed must fail")
	}
	res, err := Uninstall(ctx, cl, "b", UninstallOptions{Yes: true})
	if err != nil || res.Action != "deleted" || res.Source != "b" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if !slices.Equal(cl.deleted, []string{"Kustomization/b", "OCIRepository/b"}) {
		t.Fatalf("deleted %v", cl.deleted)
	}
	res, err = Uninstall(ctx, cl, "a", UninstallOptions{Suspend: true})
	if err != nil || res.Action != "suspended" || !slices.Contains(cl.deleted, "suspend:a") {
		t.Fatalf("got %+v, %v (%v)", res, err, cl.deleted)
	}
}

// A dependent whose root Flux is still pruning (deletion timestamp set) must
// not block uninstalling what it required.
func TestUninstallIgnoresDependentBeingDeleted(t *testing.T) {
	ctx := context.Background()
	cl := newFakeCluster(fluxcore.ClusterTypeLocal)
	installed(cl, "a", "rev1")
	installed(cl, "b", "rev2", "a")
	b := cl.roots["b"]
	b.Deleting = true
	cl.roots["b"] = b

	res, err := Uninstall(ctx, cl, "a", UninstallOptions{Yes: true})
	if err != nil || res.Action != "deleted" {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func writeBundle(t *testing.T, dir, name, rev string) {
	t.Helper()
	y := strings.NewReplacer("name: auth\n", "name: "+name+"\n", sha, rev).Replace(manifestYAML)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscover(t *testing.T) {
	profile, local := t.TempDir(), t.TempDir()
	writeBundle(t, filepath.Join(profile, "dantofa-auth"), "auth", sha)
	writeBundle(t, filepath.Join(profile, "dantofa-mon"), "mon", sha)
	if err := os.MkdirAll(filepath.Join(profile, "bin"), 0o755); err != nil { // not a bundle
		t.Fatal(err)
	}
	writeBundle(t, local, "auth", "dirty-abc")

	got, err := Discover(profile, []string{local})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names(got), []string{"auth", "mon"}) || got[0].Manifest.Spec.Source.Revision != "dirty-abc" {
		t.Fatalf("--from must replace the profile's auth: %+v", got)
	}
	if _, err := Discover("", []string{local, local}); err == nil {
		t.Fatal("the same component twice via --from must fail")
	}
	if got, err := Discover("", nil); err != nil || len(got) != 0 {
		t.Fatalf("no profile and no --from finds nothing: %v %v", got, err)
	}
}

func TestLoadBundleReportsInvalidManifest(t *testing.T) {
	dir := t.TempDir()
	writeBundle(t, dir, "cluster", sha)
	if _, err := LoadBundle(dir); err == nil || !strings.Contains(err.Error(), "platform root") {
		t.Fatalf("got %v", err)
	}
	if _, err := LoadBundle(t.TempDir()); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a directory without component.yaml must fail, got %v", err)
	}
}

// The e2e fixtures stay valid manifests, and in the dependency order the e2e
// asserts.
func TestFixturesAreValid(t *testing.T) {
	got, err := Discover("", []string{"../../../test/components/fixture-b", "../../../test/components/fixture-a"})
	if err != nil {
		t.Fatal(err)
	}
	ordered, err := Order(got, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names(ordered), []string{"fixture-a", "fixture-b"}) {
		t.Fatalf("got %v", names(ordered))
	}
}

func TestStageFluxRefusesCycles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, FluxDir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, FluxDir), filepath.Join(dir, FluxDir, "a", "loop")); err != nil {
		t.Fatal(err)
	}
	if err := StageFlux(dir, t.TempDir()); err == nil {
		t.Fatal("a symlink cycle must fail, not recurse forever")
	}
	if err := StageFlux(t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("a bundle without flux/ must fail")
	}
}

func TestDryRun(t *testing.T) {
	plan, err := DryRun([]Bundle{bundle("c", "b", "external"), bundle("b"), bundle("a")})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range plan.Install {
		got = append(got, e.Component)
	}
	if !slices.Equal(got, []string{"a", "b", "c"}) || !slices.Equal(plan.Assumed, []string{"external"}) {
		t.Fatalf("plan %+v", plan)
	}
	if _, err := DryRun([]Bundle{bundle("a", "b"), bundle("b", "a")}); err == nil {
		t.Fatal("a cycle must fail the dry run too")
	}
}

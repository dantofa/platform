package component

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
	"github.com/dantofa/platform/internal/core/retry"
)

// RootState is what install, list and uninstall read back from a Flux
// Kustomization in flux-system.
type RootState struct {
	Name        string
	Labels      map[string]string
	Annotations map[string]string
	// Vars are its inline postBuild.substitute values (a component's settings).
	Vars       map[string]string
	SourceKind string
	SourceName string
	// LastAppliedRevision is the source revision the root last applied.
	LastAppliedRevision string
	Ready               bool
	Message             string
	// Deleting is set once the root has a deletion timestamp: Flux holds it
	// (finalizer) while it prunes, so it is still listed but on its way out.
	Deleting bool
}

// Cluster is the cluster-side surface components need. Satisfied by the kube
// adapter.
type Cluster interface {
	fluxcore.Engine
	fluxcore.Applier
	fluxcore.OCISourceReconciler
	// SourceSecretStore mints a registry source's pull secret (--token).
	fluxcore.SourceSecretStore
	// ClusterVars returns the cluster-vars ConfigMap's data; found is false when
	// the cluster was never bootstrapped.
	ClusterVars(ctx context.Context) (vars map[string]string, found bool, err error)
	// Kustomization reads one Kustomization in flux-system.
	Kustomization(ctx context.Context, name string) (RootState, bool, error)
	// ComponentRoots lists the Kustomizations in flux-system carrying
	// LabelComponent.
	ComponentRoots(ctx context.Context) ([]RootState, error)
	// SourceLabels reads a source's labels; found is false when it is absent.
	SourceLabels(ctx context.Context, typ fluxcore.SourceType, name string) (labels map[string]string, found bool, err error)
	// SuspendKustomization sets spec.suspend on a Kustomization.
	SuspendKustomization(ctx context.Context, name string) error
	// SourceRevision is the revision of the artifact a source currently serves.
	SourceRevision(ctx context.Context, typ fluxcore.SourceType, name string) (string, error)
}

// Artifact is a published component: where an in-cluster OCIRepository pulls it
// from.
type Artifact struct {
	URL      string
	Tag      string
	Insecure bool
}

// Publisher pushes a bundle's flux/ tree as the OCI artifact name, stamped with
// the given provenance rather than anything read from the current directory.
// Satisfied by the local core (the kind registry).
type Publisher interface {
	Publish(ctx context.Context, name, dir, sourceURL, revision string) (Artifact, error)
}

// InstallOptions are the per-install inputs beyond the bundle.
type InstallOptions struct {
	Set   map[string]string
	Unset []string
	Env   func(string) string
	// Wait blocks until every root is Ready, up to Timeout.
	Wait    bool
	Timeout time.Duration
	// Registry resolves a published component's tag to its digest on DOKS. Nil
	// installs from git there, as if no bundle set spec.source.oci.
	Registry Registry
	// Creds authenticate registry reads. With a Password, a registry source
	// also gets a pull secret minted from them; without, it pulls anonymously.
	// Sources that are not a registry artifact ignore them, so one credential
	// (e.g. $DCTL_REGISTRY_TOKEN in CI) can serve an install --all.
	Creds Credentials
}

// InstallResult reports one installed component.
type InstallResult struct {
	Component  string `json:"component"`
	Revision   string `json:"revision"`
	SourceKind string `json:"source_kind"`
	Source     string `json:"source"`
	URL        string `json:"url"`
	// Digest is the registry artifact a registry source is pinned to.
	Digest string   `json:"digest,omitempty"`
	Roots  []string `json:"roots"`
	// Settings names the settings written (values are not echoed).
	Settings []string `json:"settings,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Ready    bool     `json:"ready,omitempty"`
}

// waitInterval is how often a --wait polls the roots.
var waitInterval = 5 * time.Second

// Install delivers one component to the cluster and applies its roots:
//
//  1. read cluster-vars, and check requires (platform version, layers,
//     components), failing by name before anything is written;
//  2. refuse to take over a root or source that belongs to something else;
//  3. resolve the settings, keeping the values already installed;
//  4. deliver the source (see deliverSource): the registry artifact a bundle
//     was read from; on kind, a push of the bundle's flux/ tree to the kind
//     registry (pub); on DOKS, the signed registry artifact when the manifest
//     names one, else a GitRepository pinned to the manifest's commit;
//  5. apply the roots, labelled and annotated, then optionally wait for them.
//
// Idempotent: a re-run with the same inputs rewrites identical objects.
func Install(ctx context.Context, cl Cluster, pub Publisher, b Bundle, opts InstallOptions) (InstallResult, error) {
	m := b.Manifest
	name := m.Metadata.Name
	res := InstallResult{Component: name, Revision: m.Spec.Source.Revision}

	vars, found, err := cl.ClusterVars(ctx)
	if err != nil {
		return res, err
	}
	if !found {
		return res, fmt.Errorf("no %s ConfigMap in flux-system: bootstrap the cluster before installing components",
			fluxcore.ClusterVarsName)
	}
	warning, err := CheckPlatform(m.Spec.Requires.Platform, vars[fluxcore.VarPlatformVersion])
	if err != nil {
		return res, fmt.Errorf("component %q: %w", name, err)
	}
	if warning != "" {
		res.Warnings = append(res.Warnings, warning)
	}
	installed, err := installedRoots(ctx, cl)
	if err != nil {
		return res, err
	}
	if err := checkRequirements(ctx, cl, m, installed); err != nil {
		return res, err
	}
	existing, err := checkOwnership(ctx, cl, m)
	if err != nil {
		return res, err
	}
	settings, err := ResolveSettings(m, SettingsInput{
		Set: opts.Set, Unset: opts.Unset, Env: opts.Env, Existing: existing,
	})
	if err != nil {
		return res, fmt.Errorf("component %q: %w", name, err)
	}
	for _, s := range m.Spec.Settings {
		if _, ok := settings[s.Name]; ok {
			res.Settings = append(res.Settings, s.Name)
		}
	}

	src, gitPaths, err := deliverSource(ctx, cl, pub, b, vars[fluxcore.VarClusterType], opts)
	if err != nil {
		return res, err
	}
	res.SourceKind, res.Source, res.URL, res.Digest = src.Type.FluxKind(), src.Name, src.URL, src.Digest

	deps := defaultDependsOn(m, installed)
	annotations := map[string]string{AnnotationRevision: m.Spec.Source.Revision}
	if len(m.Spec.Requires.Components) > 0 {
		annotations[AnnotationRequires] = strings.Join(m.Spec.Requires.Components, ",")
	}
	for _, r := range m.Spec.Roots {
		root := fluxcore.ReconcileRoot{
			Name:          r.Name,
			Path:          r.Path,
			SourceKind:    src.Type.FluxKind(),
			SourceName:    name,
			DependsOn:     deps,
			Substitute:    r.Substitute,
			Interval:      r.Interval.Duration,
			RetryInterval: r.RetryInterval.Duration,
			Timeout:       r.Timeout.Duration,
			NoPrune:       r.Prune != nil && !*r.Prune,
			Labels:        map[string]string{LabelComponent: name},
			Annotations:   annotations,
		}
		if gitPaths {
			root.Path = m.gitPath(r)
		}
		if len(r.DependsOn) > 0 {
			root.DependsOn = r.DependsOn
		}
		if r.Substitute && len(settings) > 0 {
			root.Vars = settings
		}
		if err := cl.ApplyReconcileRoot(ctx, root); err != nil {
			return res, fmt.Errorf("applying root %q: %w", r.Name, err)
		}
		res.Roots = append(res.Roots, r.Name)
	}
	if err := removeStaleSource(ctx, cl, name, src.Type); err != nil {
		return res, err
	}
	for _, st := range installed[name] {
		if !slices.ContainsFunc(m.Spec.Roots, func(r Root) bool { return r.Name == st.Name }) {
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"root %q is no longer in the manifest and was left in place (deleting it prunes what it applied); "+
					"remove it with `dctl flux kustomization delete %s`", st.Name, st.Name))
		}
	}

	if opts.Wait {
		// Ready alone is not enough: right after a re-install the roots still
		// report Ready for the previous artifact until Flux notices the new one.
		revision, err := cl.SourceRevision(ctx, src.Type, name)
		if err != nil {
			return res, err
		}
		if err := waitRoots(ctx, cl, res.Roots, revision, opts.Timeout); err != nil {
			return res, fmt.Errorf("component %q: %w", name, err)
		}
		res.Ready = true
	}
	return res, nil
}

// InstallAll installs bundles in dependency order (see Order), each one
// completely -- waited for, with opts.Wait -- before the next.
func InstallAll(ctx context.Context, cl Cluster, pub Publisher, bundles []Bundle, opts InstallOptions) ([]InstallResult, error) {
	if len(opts.Set) > 0 || len(opts.Unset) > 0 {
		return nil, errors.New("--set/--unset name one component's settings: install that component " +
			"on its own, or give the values through each setting's env variable")
	}
	installed, err := installedRoots(ctx, cl)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for n := range installed {
		names[n] = true
	}
	ordered, err := Order(bundles, names)
	if err != nil {
		return nil, err
	}
	results := make([]InstallResult, 0, len(ordered))
	for _, b := range ordered {
		res, err := Install(ctx, cl, pub, b, opts)
		if err != nil {
			return results, err
		}
		results = append(results, res)
	}
	return results, nil
}

// installedRoots groups the cluster's component roots by component name.
func installedRoots(ctx context.Context, cl Cluster) (map[string][]RootState, error) {
	roots, err := cl.ComponentRoots(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]RootState{}
	for _, r := range roots {
		n := r.Labels[LabelComponent]
		out[n] = append(out[n], r)
	}
	return out, nil
}

// checkRequirements fails, naming every missing piece, when a required platform
// layer or component is not on the cluster -- so an older platform fails here by
// name instead of as a root that never turns Ready.
func checkRequirements(ctx context.Context, cl Cluster, m Manifest, installed map[string][]RootState) error {
	var missingLayers []string
	for _, l := range m.Spec.Requires.Layers {
		_, found, err := cl.Kustomization(ctx, l)
		if err != nil {
			return err
		}
		if !found {
			missingLayers = append(missingLayers, l)
		}
	}
	var errs []error
	if len(missingLayers) > 0 {
		hint := "update the platform and re-run bootstrap"
		if p := m.Spec.Requires.Platform; p != "" {
			hint = "move the cluster to a platform " + p + " and re-run bootstrap"
		}
		errs = append(errs, fmt.Errorf("component %q requires platform layer(s) %s, missing from the cluster: %s",
			m.Metadata.Name, strings.Join(missingLayers, ", "), hint))
	}
	for _, c := range m.Spec.Requires.Components {
		if len(installed[c]) == 0 {
			errs = append(errs, fmt.Errorf("component %q requires component %q, which is not installed: "+
				"install it first (`dctl component install --all` installs in dependency order)", m.Metadata.Name, c))
		}
	}
	return errors.Join(errs...)
}

// checkOwnership refuses to replace a root or source that exists but belongs to
// something else (the platform's nested stacks, another component, a leaf's own
// root). It returns the component's currently installed settings, read from its
// substituting roots, for retention.
func checkOwnership(ctx context.Context, cl Cluster, m Manifest) (map[string]string, error) {
	name := m.Metadata.Name
	existing := map[string]string{}
	for _, r := range m.Spec.Roots {
		st, found, err := cl.Kustomization(ctx, r.Name)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if owner := st.Labels[LabelComponent]; owner != name {
			return nil, fmt.Errorf("a Kustomization named %q already exists in flux-system and does not belong to "+
				"component %q (%s); rename the root", r.Name, name, ownerOf(owner))
		}
		for _, s := range m.Spec.Settings {
			if v, ok := st.Vars[s.Name]; ok {
				if _, seen := existing[s.Name]; !seen {
					existing[s.Name] = v
				}
			}
		}
	}
	for _, typ := range []fluxcore.SourceType{fluxcore.SourceOCI, fluxcore.SourceGit} {
		labels, found, err := cl.SourceLabels(ctx, typ, name)
		if err != nil {
			return nil, err
		}
		if found && labels[LabelComponent] != name {
			return nil, fmt.Errorf("a %s named %q already exists in flux-system and does not belong to component %q (%s)",
				typ.FluxKind(), name, name, ownerOf(labels[LabelComponent]))
		}
	}
	return existing, nil
}

func ownerOf(label string) string {
	if label == "" {
		return "it is not a component's"
	}
	return "it belongs to component " + label
}

// deliverSource registers the component's source and reports whether root paths
// resolve inside the whole repository (git) rather than the bundle (OCI):
//
//   - a bundle read from a registry installs from that artifact, on any cluster;
//   - on kind, the bundle is pushed to the kind registry, so it works offline;
//   - on DOKS, a manifest with spec.source.oci installs the signed artifact its
//     revision was published as, else a GitRepository pinned to the revision.
func deliverSource(ctx context.Context, cl Cluster, pub Publisher, b Bundle, clusterType string, opts InstallOptions) (fluxcore.SourceSpec, bool, error) {
	m := b.Manifest
	name := m.Metadata.Name
	meta := func(s *fluxcore.SourceSpec) {
		s.Labels = map[string]string{LabelComponent: name}
		s.Annotations = map[string]string{AnnotationRevision: m.Spec.Source.Revision}
	}
	if clusterType != fluxcore.ClusterTypeLocal && clusterType != fluxcore.ClusterTypeDOKS {
		if clusterType == "" {
			return fluxcore.SourceSpec{}, false, fmt.Errorf("the cluster does not record its type (%s in %s): "+
				"it was bootstrapped before components were supported; re-run bootstrap with a current dctl",
				fluxcore.VarClusterType, fluxcore.ClusterVarsName)
		}
		return fluxcore.SourceSpec{}, false, fmt.Errorf("unknown cluster type %q in %s", clusterType, fluxcore.ClusterVarsName)
	}
	registry := b.Remote
	if registry == nil && clusterType == fluxcore.ClusterTypeDOKS && m.Spec.Source.OCI != "" && opts.Registry != nil {
		ref, err := ParseReference(m.Spec.Source.OCI)
		if err != nil {
			return fluxcore.SourceSpec{}, false, err
		}
		if ref.Digest == "" {
			if ref.Digest, err = resolveDigest(ctx, opts.Registry, ref.Repository, m.Spec.Source.Revision, opts.Creds); err != nil {
				return fluxcore.SourceSpec{}, false, fmt.Errorf("component %q: %w", name, err)
			}
		}
		registry = &ref
	}
	switch {
	case registry != nil:
		spec := fluxcore.SourceSpec{
			Type: fluxcore.SourceOCI, Name: name, URL: registry.URL(), Digest: registry.Digest, Verify: signer(),
			Token: opts.Creds.Password, Username: opts.Creds.Username,
		}
		meta(&spec)
		if _, err := fluxcore.AddSource(ctx, cl, cl, spec); err != nil {
			return spec, false, fmt.Errorf("component %q: %w", name, err)
		}
		return spec, false, nil
	case clusterType == fluxcore.ClusterTypeLocal:
		if pub == nil {
			return fluxcore.SourceSpec{}, false, errors.New("this is a local cluster: publishing to its registry needs a publisher")
		}
		art, err := pub.Publish(ctx, name, b.Dir, m.Spec.Source.URL, m.Spec.Source.Revision)
		if err != nil {
			return fluxcore.SourceSpec{}, false, fmt.Errorf("publishing component %q: %w", name, err)
		}
		spec := fluxcore.SourceSpec{
			Type: fluxcore.SourceOCI, Name: name, URL: art.URL, Revision: art.Tag, Insecure: art.Insecure,
		}
		meta(&spec)
		if _, err := fluxcore.AddSource(ctx, cl, nil, spec); err != nil {
			return spec, false, err
		}
		// A re-install pushes a new artifact under the same tag, which an
		// unchanged source would only notice on its next interval: pull it now,
		// so the roots (and a --wait) see this revision.
		if err := fluxcore.ReconcileOCISource(ctx, cl, name); err != nil {
			return spec, false, err
		}
		return spec, false, nil
	default:
		rev := m.Spec.Source.Revision
		if !fluxcore.IsCommitSHA(rev) {
			return fluxcore.SourceSpec{}, false, fmt.Errorf("component %q is at revision %q, which is not a commit "+
				"(a dirty or local build?): a git source can only be pinned to a full commit SHA; "+
				"install from a committed build", name, rev)
		}
		spec := fluxcore.SourceSpec{Type: fluxcore.SourceGit, Name: name, URL: m.Spec.Source.URL, Commit: rev}
		meta(&spec)
		if _, err := fluxcore.AddSource(ctx, cl, nil, spec); err != nil {
			return spec, true, err
		}
		return spec, true, nil
	}
}

// removeStaleSource deletes the component's source of the other kind, left
// behind when its delivery changed (a DOKS component moving from git to its
// registry artifact, or back). It runs once the roots point at the new source, so
// nothing is reading it.
func removeStaleSource(ctx context.Context, cl Cluster, name string, current fluxcore.SourceType) error {
	stale := fluxcore.SourceGit
	if current == fluxcore.SourceGit {
		stale = fluxcore.SourceOCI
	}
	labels, found, err := cl.SourceLabels(ctx, stale, name)
	if err != nil || !found || labels[LabelComponent] != name {
		return err
	}
	return fluxcore.RemoveSource(ctx, cl, stale, name)
}

// defaultDependsOn is what a root depends on unless it says otherwise: the
// required platform layers, then every root of each required component.
func defaultDependsOn(m Manifest, installed map[string][]RootState) []string {
	deps := slices.Clone(m.Spec.Requires.Layers)
	for _, c := range m.Spec.Requires.Components {
		names := make([]string, 0, len(installed[c]))
		for _, r := range installed[c] {
			names = append(names, r.Name)
		}
		slices.Sort(names)
		deps = append(deps, names...)
	}
	return deps
}

// waitRoots polls until every named root has applied revision (when given) and
// is Ready, or timeout elapses, riding out transient API failures (see
// retry.Transient) and failing fast on any other.
func waitRoots(ctx context.Context, cl Cluster, names []string, revision string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		var pending []string
		var transient error
		for _, n := range names {
			st, found, err := cl.Kustomization(ctx, n)
			switch {
			case err != nil && retry.Transient(err):
				transient = err
				pending = append(pending, n+": "+err.Error())
			case err != nil:
				return err
			case !found:
				pending = append(pending, n+": not found")
			case revision != "" && st.LastAppliedRevision != revision:
				pending = append(pending, fmt.Sprintf("%s: has not applied %s yet (at %q)", n, revision, st.LastAppliedRevision))
			case !st.Ready:
				msg := st.Message
				if msg == "" {
					msg = "not ready"
				}
				pending = append(pending, n+": "+msg)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			if transient != nil && len(pending) == 1 {
				return transient
			}
			return fmt.Errorf("roots not Ready after %s:\n  %s", timeout, strings.Join(pending, "\n  "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitInterval):
		}
	}
}

// Installed reports one component on the cluster.
type Installed struct {
	Component string       `json:"component"`
	Revision  string       `json:"revision"`
	Requires  []string     `json:"requires,omitempty"`
	Roots     []RootStatus `json:"roots"`
	Ready     bool         `json:"ready"`
	// Bundle is the revision of the same component's bundle found locally (the
	// devbox profile), and Outdated flags that it differs from the installed one.
	Bundle   string `json:"bundle_revision,omitempty"`
	Outdated bool   `json:"outdated,omitempty"`
}

// RootStatus is one root's readiness.
type RootStatus struct {
	Name    string `json:"name"`
	Ready   bool   `json:"ready"`
	Message string `json:"message,omitempty"`
}

// List reports the installed components (from the labels on their roots), sorted
// by name, comparing each with the local bundle of the same name when there is
// one. Never nil.
func List(ctx context.Context, cl Cluster, bundles []Bundle) ([]Installed, error) {
	installed, err := installedRoots(ctx, cl)
	if err != nil {
		return nil, err
	}
	local := map[string]string{}
	for _, b := range bundles {
		local[b.Manifest.Metadata.Name] = b.Manifest.Spec.Source.Revision
	}
	out := []Installed{}
	for name, roots := range installed {
		slices.SortFunc(roots, func(a, b RootState) int { return strings.Compare(a.Name, b.Name) })
		inst := Installed{Component: name, Ready: true}
		for _, r := range roots {
			if inst.Revision == "" {
				inst.Revision = r.Annotations[AnnotationRevision]
			}
			if inst.Requires == nil {
				inst.Requires = requiresOf(r)
			}
			inst.Roots = append(inst.Roots, RootStatus{Name: r.Name, Ready: r.Ready, Message: r.Message})
			inst.Ready = inst.Ready && r.Ready
		}
		if rev, ok := local[name]; ok {
			inst.Bundle, inst.Outdated = rev, rev != inst.Revision
		}
		out = append(out, inst)
	}
	slices.SortFunc(out, func(a, b Installed) int { return strings.Compare(a.Component, b.Component) })
	return out, nil
}

func requiresOf(r RootState) []string {
	v := r.Annotations[AnnotationRequires]
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// UninstallOptions choose how far uninstall goes. Exactly one must be set.
type UninstallOptions struct {
	// Yes deletes the roots and the source. Roots prune, so everything they
	// applied goes too -- a component's database included.
	Yes bool
	// Suspend stops reconciling the roots and leaves everything in place.
	Suspend bool
}

// UninstallResult reports what uninstall did.
type UninstallResult struct {
	Component string   `json:"component"`
	Action    string   `json:"action"` // deleted | suspended
	Roots     []string `json:"roots"`
	Source    string   `json:"source,omitempty"`
}

// Uninstall removes (Yes) or suspends (Suspend) an installed component. It
// refuses while another installed component requires it, and refuses outright
// without one of the two options: deleting a root prunes what it applied, which
// for a stateful component is its data.
func Uninstall(ctx context.Context, cl Cluster, name string, opts UninstallOptions) (UninstallResult, error) {
	res := UninstallResult{Component: name}
	installed, err := installedRoots(ctx, cl)
	if err != nil {
		return res, err
	}
	roots := installed[name]
	if len(roots) == 0 {
		return res, fmt.Errorf("component %q is not installed", name)
	}
	var dependents []string
	for other, rs := range installed {
		// A dependent already being uninstalled no longer counts: its delete
		// returns before Flux has pruned it, so `uninstall b && uninstall a`
		// would otherwise be refused while b's root lingers.
		if other != name && len(rs) > 0 && !rs[0].Deleting && slices.Contains(requiresOf(rs[0]), name) {
			dependents = append(dependents, other)
		}
	}
	if len(dependents) > 0 {
		slices.Sort(dependents)
		return res, fmt.Errorf("component %q is required by %s: uninstall those first",
			name, strings.Join(dependents, ", "))
	}
	switch {
	case opts.Yes && opts.Suspend:
		return res, errors.New("--yes and --suspend are alternatives: pick one")
	case !opts.Yes && !opts.Suspend:
		return res, fmt.Errorf("uninstalling %q deletes everything its roots applied (they prune), stateful data "+
			"such as databases included: pass --yes to proceed, or --suspend to stop reconciling and keep it all", name)
	}
	slices.SortFunc(roots, func(a, b RootState) int { return strings.Compare(a.Name, b.Name) })
	for _, r := range roots {
		res.Roots = append(res.Roots, r.Name)
	}
	if opts.Suspend {
		res.Action = "suspended"
		for _, r := range roots {
			if err := cl.SuspendKustomization(ctx, r.Name); err != nil {
				return res, err
			}
		}
		return res, nil
	}
	res.Action = "deleted"
	for _, r := range roots {
		if err := cl.DeleteKustomization(ctx, r.Name); err != nil {
			return res, err
		}
	}
	// The source is deleted only when it is this component's own: a root could
	// have been repointed at something shared by hand.
	src := roots[0]
	typ := fluxcore.SourceOCI
	if src.SourceKind == fluxcore.SourceGit.FluxKind() {
		typ = fluxcore.SourceGit
	}
	labels, found, err := cl.SourceLabels(ctx, typ, src.SourceName)
	if err != nil {
		return res, err
	}
	if found && labels[LabelComponent] == name {
		if err := fluxcore.RemoveSource(ctx, cl, typ, src.SourceName); err != nil {
			return res, err
		}
		res.Source = src.SourceName
	}
	return res, nil
}

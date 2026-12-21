// Package component holds the framework-free logic for installing intermediate
// components: projects that sit between the platform and a leaf app (dantofa/auth
// is the first) and ship their own Flux tree plus a component.yaml manifest. It
// validates the manifest, checks the cluster meets its requirements, delivers its
// source (an OCI push to the kind registry, or a GitRepository pinned to a commit
// on DOKS) and applies its reconcile roots. The cluster is reached through the
// Cluster and Publisher interfaces, satisfied by the kube adapter and the local
// core, so this package imports neither cobra nor a client SDK.
//
// What is installed is recorded on the Flux objects themselves (a label plus
// revision and requires annotations on each root), never in a separate registry:
// list, the uninstall guard and settings retention all read it back from there,
// so it cannot drift from the cluster.
package component

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

// Manifest identity and the metadata dctl stamps on what it creates.
const (
	APIVersion = "dantofa.dev/v1alpha1"
	Kind       = "Component"
	// ManifestFile is the manifest's file name, next to the bundle's flux/ tree.
	ManifestFile = "component.yaml"
	// FluxDir is the bundle's GitOps tree, published with its flux/ prefix so a
	// root's path (./flux/<name>) resolves the same in the artifact as in git.
	FluxDir = "flux"

	// LabelComponent marks every object install creates with the component's name.
	LabelComponent = "dantofa.dev/component"
	// AnnotationRevision records the installed revision on each root.
	AnnotationRevision = "dantofa.dev/component-revision"
	// AnnotationRequires lists the components a component requires
	// (comma-separated), so uninstall can refuse to remove a dependency.
	AnnotationRequires = "dantofa.dev/component-requires"
)

// Manifest is a component.yaml: the hard-coded reconcile root a component used
// to write by hand, as data.
type Manifest struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       Spec     `json:"spec"`
}

// Metadata names the component: also its artifact, source and label value.
type Metadata struct {
	Name string `json:"name"`
}

// Spec is the component's source, requirements, settings and roots.
type Spec struct {
	Source   Source    `json:"source"`
	Requires Requires  `json:"requires,omitempty"`
	Settings []Setting `json:"settings,omitempty"`
	Roots    []Root    `json:"roots"`
}

// Source is where the component's tree comes from and at which revision.
type Source struct {
	// URL is the component's repository (also the provenance on its artifact).
	URL string `json:"url"`
	// Revision is the commit the bundle was built from, written by the
	// component's flake (self.rev); a local build may write dirty-<x>, which
	// can be published to kind but never pinned on DOKS.
	Revision string `json:"revision"`
	// Path is the bundle directory's location inside the repository, for a
	// component that does not live at its repository's root. Empty for the root.
	// It prefixes root paths on a git source only: the OCI artifact is the
	// bundle's own flux/ tree.
	Path string `json:"path,omitempty"`
	// OCI is the registry repository the component publishes to with the
	// platform's publish-component workflow (ghcr.io/dantofa/<name>), optionally
	// pinned @sha256:.... When set, a DOKS install pulls the signed artifact
	// tagged with Revision, pinned to its digest and verified, instead of cloning
	// the repository at that commit. Kind still publishes the bundle locally.
	OCI string `json:"oci,omitempty"`
}

// Requires is what must be on the cluster before the component is installed.
type Requires struct {
	// Platform is a minimum platform version, ">=YYYY.MM.DD" (a CalVer date).
	Platform string `json:"platform,omitempty"`
	// Layers are platform Kustomizations in flux-system (e.g. ingress, kro).
	Layers []string `json:"layers,omitempty"`
	// Components are other components, by name.
	Components []string `json:"components,omitempty"`
}

// Setting is a per-cluster value a component takes, written as a
// postBuild.substitute entry on its substituting roots.
type Setting struct {
	// Name is the ${variable} the component's manifests reference.
	Name string `json:"name"`
	// Env is the environment variable a value is read from when --set gives none.
	Env string `json:"env,omitempty"`
	// Pattern is an anchored regular expression every value must match. Flux
	// substitutes into re-serialized YAML, where a value lands as a plain scalar,
	// so it has to stay one: the pattern is what keeps a value from breaking the
	// manifest it is substituted into.
	Pattern string `json:"pattern"`
}

// Root is one reconcile root (a Flux Kustomization in flux-system).
type Root struct {
	Name          string   `json:"name"`
	Path          string   `json:"path"`
	Interval      Duration `json:"interval,omitempty"`
	RetryInterval Duration `json:"retryInterval,omitempty"`
	Timeout       Duration `json:"timeout,omitempty"`
	// Prune defaults to true.
	Prune *bool `json:"prune,omitempty"`
	// Substitute binds cluster-vars (substituteFrom) and the settings.
	Substitute bool `json:"substitute,omitempty"`
	// DependsOn defaults to requires.layers plus the required components' roots.
	DependsOn []string `json:"dependsOn,omitempty"`
}

// Duration is a Go duration written as a string ("20m", "1m30s").
type Duration struct{ time.Duration }

// UnmarshalJSON parses a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration must be a string like \"10m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalJSON writes the duration back as a string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// ReservedNames are the platform's own reconcile roots and source. A component
// may not take one as its name or a root's: its root would replace the
// platform's. Install additionally refuses any existing Kustomization or source
// it does not own, which covers the nested platform stacks (kyverno, kro, ...).
var ReservedNames = []string{
	fluxcore.DefaultSourceName,
	fluxcore.ClusterRootName,
	fluxcore.LocalRequirementsRootName,
	fluxcore.IngressRootName,
	fluxcore.LocalCARootName,
	fluxcore.ExternalDNSRootName,
	fluxcore.CloudflareAPITokenRootName,
	fluxcore.LetsEncryptRootName,
	fluxcore.EchoRootName,
	fluxcore.MetricsRemoteRootName,
	fluxcore.GrafanaCloudRootName,
}

// clusterVarNames are the cluster-vars keys. A setting may not shadow one:
// inline substitutions take precedence over substituteFrom, so a setting named
// base_domain would silently rebind the cluster's own value.
var clusterVarNames = []string{
	fluxcore.VarSourceKind, fluxcore.VarSourceName, fluxcore.VarBaseDomain,
	fluxcore.VarClusterName, fluxcore.VarBitwardenOrgID, fluxcore.VarBitwardenProjectID,
	fluxcore.VarTLSIssuer, fluxcore.VarACMEServer, fluxcore.VarDNSZone,
	fluxcore.VarStorageClass, fluxcore.VarEnv, fluxcore.VarPlatformVersion,
	fluxcore.VarClusterType, fluxcore.VarNodeHourlyPrice, fluxcore.VarNodeTransferGiB,
	fluxcore.VarBlockStorageGiBHourly, fluxcore.VarLBHourlyPrice,
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// validName reports whether n is a DNS-1123 label: a valid Kubernetes object
// name and OCI repository component alike.
func validName(n string) bool { return len(n) <= 63 && nameRE.MatchString(n) }

// Parse decodes a component.yaml strictly: an unknown field is an error, so a
// misspelt key fails here instead of being silently ignored.
func Parse(data []byte) (Manifest, error) {
	var m Manifest
	if err := yaml.UnmarshalStrict(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parsing %s: %w", ManifestFile, err)
	}
	return m, nil
}

// Validate checks the manifest against the schema. Every problem is reported at
// once, so an author fixes them in one pass.
func (m Manifest) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if m.APIVersion != APIVersion || m.Kind != Kind {
		add("apiVersion/kind must be %s/%s, got %s/%s", APIVersion, Kind, m.APIVersion, m.Kind)
	}
	name := m.Metadata.Name
	switch {
	case !validName(name):
		add("metadata.name %q must be a lowercase DNS label (letters, digits, dashes; at most 63)", name)
	case slices.Contains(ReservedNames, name):
		add("metadata.name %q is a platform root or source; pick another name", name)
	}

	src := m.Spec.Source
	if src.URL == "" {
		add("spec.source.url is required")
	}
	switch {
	case src.Revision == "":
		add("spec.source.revision is required (the commit the bundle was built from)")
	case allDigits(src.Revision) && len(src.Revision) < 40:
		// An unquoted all-digit SHA is a YAML number, and loses its leading
		// zeros on the way in.
		add("spec.source.revision %q was read as a number: quote it", src.Revision)
	}
	if src.Path != "" && !cleanRelative(src.Path) {
		add("spec.source.path %q must be a relative path inside the repository", src.Path)
	}
	if src.OCI != "" {
		if err := validateOCI(src.OCI); err != nil {
			add("spec.source.oci: %v", err)
		}
	}

	req := m.Spec.Requires
	if req.Platform != "" {
		if _, err := parseRequirement(req.Platform); err != nil {
			add("spec.requires.platform: %v", err)
		}
	}
	for _, l := range req.Layers {
		if !validName(l) {
			add("spec.requires.layers: %q is not a valid Kustomization name", l)
		}
	}
	for _, c := range req.Components {
		switch {
		case !validName(c):
			add("spec.requires.components: %q is not a valid component name", c)
		case c == name:
			add("spec.requires.components: a component cannot require itself")
		}
	}

	substitutes := false
	for _, r := range m.Spec.Roots {
		substitutes = substitutes || r.Substitute
	}
	seenSetting := map[string]bool{}
	for _, s := range m.Spec.Settings {
		switch {
		case !fluxcore.IsVarName(s.Name):
			add("spec.settings: %q is not a valid variable name", s.Name)
		case seenSetting[s.Name]:
			add("spec.settings: %q is declared twice", s.Name)
		case slices.Contains(clusterVarNames, s.Name):
			add("spec.settings: %q shadows the cluster-vars key of that name", s.Name)
		}
		seenSetting[s.Name] = true
		if s.Env != "" && !fluxcore.IsVarName(s.Env) {
			add("spec.settings.%s: env %q is not a valid environment variable name", s.Name, s.Env)
		}
		if err := checkPattern(s.Pattern); err != nil {
			add("spec.settings.%s: %v", s.Name, err)
		}
	}
	if len(m.Spec.Settings) > 0 && !substitutes {
		add("spec.settings are declared but no root sets substitute: true, so none would be applied")
	}

	if len(m.Spec.Roots) == 0 {
		add("spec.roots must list at least one root")
	}
	seenRoot := map[string]bool{}
	for _, r := range m.Spec.Roots {
		switch {
		case !validName(r.Name):
			add("spec.roots: %q is not a valid Kustomization name", r.Name)
		case slices.Contains(ReservedNames, r.Name):
			add("spec.roots: %q is a platform root; pick another name", r.Name)
		case seenRoot[r.Name]:
			add("spec.roots: %q is declared twice", r.Name)
		}
		seenRoot[r.Name] = true
		if !strings.HasPrefix(r.Path, "./") || !cleanRelative(strings.TrimPrefix(r.Path, "./")) {
			add("spec.roots.%s: path %q must be relative to the bundle and start with ./ (e.g. ./flux/%s)",
				r.Name, r.Path, name)
		}
		for _, d := range []Duration{r.Interval, r.RetryInterval, r.Timeout} {
			if d.Duration < 0 {
				add("spec.roots.%s: durations must not be negative", r.Name)
			}
		}
		for _, d := range r.DependsOn {
			switch {
			case !validName(d):
				add("spec.roots.%s: dependsOn %q is not a valid Kustomization name", r.Name, d)
			case d == r.Name:
				add("spec.roots.%s: a root cannot depend on itself", r.Name)
			}
		}
	}
	return errors.Join(errs...)
}

func allDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// checkPattern requires a setting pattern that compiles and is anchored at both
// ends: an unanchored pattern matches any value containing it, which validates
// nothing.
func checkPattern(p string) error {
	if p == "" {
		return errors.New("pattern is required: a value must be shown to stay a plain YAML scalar")
	}
	if !strings.HasPrefix(p, "^") || !strings.HasSuffix(p, "$") {
		return fmt.Errorf("pattern %q must be anchored (^...$) so it validates the whole value", p)
	}
	if _, err := regexp.Compile(p); err != nil {
		return fmt.Errorf("pattern %q: %w", p, err)
	}
	return nil
}

// cleanRelative reports whether p is a relative path that stays inside its base.
func cleanRelative(p string) bool {
	if p == "" || path.IsAbs(p) {
		return false
	}
	c := path.Clean(p)
	return c != ".." && !strings.HasPrefix(c, "../")
}

// gitPath is a root's path in the component's repository: prefixed with
// spec.source.path when the bundle is not at the repository root.
func (m Manifest) gitPath(r Root) string {
	if m.Spec.Source.Path == "" {
		return r.Path
	}
	return "./" + path.Join(m.Spec.Source.Path, strings.TrimPrefix(r.Path, "./"))
}

// Bundle is a component to install: its manifest and either the directory
// holding it (and its flux/ tree) or, for one read from a registry, the
// artifact it came from.
type Bundle struct {
	Dir      string
	Manifest Manifest
	// Remote is the digest-pinned artifact a registry bundle was read from
	// (LoadRemote); nil for a bundle on disk.
	Remote *Reference
}

// LoadBundle reads and validates dir/component.yaml.
func LoadBundle(dir string) (Bundle, error) {
	data, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return Bundle{}, fmt.Errorf("reading the component manifest: %w", err)
	}
	m, err := Parse(data)
	if err != nil {
		return Bundle{}, fmt.Errorf("%s: %w", dir, err)
	}
	if err := m.Validate(); err != nil {
		return Bundle{}, fmt.Errorf("%s: invalid %s:\n%w", dir, ManifestFile, err)
	}
	return Bundle{Dir: dir, Manifest: m}, nil
}

// Discover finds the bundles to install: every <packagesDir>/*/component.yaml
// (the devbox profile, when packagesDir is set) plus each --from directory. A
// --from bundle replaces a profile bundle of the same name, so a leaf can test a
// local build of a component it also has pinned; two --from bundles of one name
// are an error. The result is sorted by name.
func Discover(packagesDir string, from []string) ([]Bundle, error) {
	byName := map[string]Bundle{}
	if packagesDir != "" {
		manifests, err := filepath.Glob(filepath.Join(packagesDir, "*", ManifestFile))
		if err != nil {
			return nil, err
		}
		for _, mf := range manifests {
			b, err := LoadBundle(filepath.Dir(mf))
			if err != nil {
				return nil, err
			}
			if prev, dup := byName[b.Manifest.Metadata.Name]; dup {
				return nil, fmt.Errorf("component %q is in both %s and %s", b.Manifest.Metadata.Name, prev.Dir, b.Dir)
			}
			byName[b.Manifest.Metadata.Name] = b
		}
	}
	explicit := map[string]string{}
	for _, dir := range from {
		b, err := LoadBundle(dir)
		if err != nil {
			return nil, err
		}
		n := b.Manifest.Metadata.Name
		if prev, dup := explicit[n]; dup {
			return nil, fmt.Errorf("component %q is given twice (--from %s and --from %s)", n, prev, dir)
		}
		explicit[n] = dir
		byName[n] = b
	}
	out := make([]Bundle, 0, len(byName))
	for _, b := range byName {
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b Bundle) int { return strings.Compare(a.Manifest.Metadata.Name, b.Manifest.Metadata.Name) })
	return out, nil
}

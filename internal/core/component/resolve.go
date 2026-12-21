package component

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// SettingsInput is where a setting's value can come from, in precedence order:
// Set (--set), then the setting's Env, then Existing (the value already on the
// installed roots). Unset (--unset) clears a setting instead.
type SettingsInput struct {
	Set      map[string]string
	Unset    []string
	Env      func(string) string
	Existing map[string]string
}

// ResolveSettings computes the values written to the component's substituting
// roots. A setting with no --set, env value or existing value is left unset.
//
// Existing is what makes a routine re-install safe: without it, re-running
// install without the original --set or env would drop a value and re-render
// the component with its defaults (for auth, a changed HelmRelease and an
// unwanted upgrade). Clearing a value takes an explicit --unset.
func ResolveSettings(m Manifest, in SettingsInput) (map[string]string, error) {
	declared := map[string]Setting{}
	names := make([]string, 0, len(m.Spec.Settings))
	for _, s := range m.Spec.Settings {
		declared[s.Name] = s
		names = append(names, s.Name)
	}
	known := "none"
	if len(names) > 0 {
		known = strings.Join(names, ", ")
	}
	for n := range in.Set {
		if _, ok := declared[n]; !ok {
			return nil, fmt.Errorf("--set %s: component %q has no such setting (settings: %s)", n, m.Metadata.Name, known)
		}
		if slices.Contains(in.Unset, n) {
			return nil, fmt.Errorf("%s is both --set and --unset", n)
		}
	}
	for _, n := range in.Unset {
		if _, ok := declared[n]; !ok {
			return nil, fmt.Errorf("--unset %s: component %q has no such setting (settings: %s)", n, m.Metadata.Name, known)
		}
	}

	out := map[string]string{}
	for _, s := range m.Spec.Settings {
		value, from, ok := settingValue(s, in)
		if !ok {
			continue
		}
		if err := checkValue(s, value); err != nil {
			return nil, fmt.Errorf("setting %s (from %s): %w", s.Name, from, err)
		}
		out[s.Name] = value
	}
	return out, nil
}

// settingValue picks one setting's value by precedence, reporting where it came
// from for error messages.
func settingValue(s Setting, in SettingsInput) (value, from string, ok bool) {
	if v, set := in.Set[s.Name]; set {
		return v, "--set", true
	}
	if s.Env != "" && in.Env != nil {
		if v := in.Env(s.Env); v != "" {
			return v, "$" + s.Env, true
		}
	}
	if slices.Contains(in.Unset, s.Name) {
		return "", "", false
	}
	if v, kept := in.Existing[s.Name]; kept {
		return v, "the installed component", true
	}
	return "", "", false
}

// checkValue validates a value against its setting's pattern. A line break is
// refused whatever the pattern says: it can never stay a plain scalar.
func checkValue(s Setting, value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("value contains a line break")
	}
	re, err := regexp.Compile(s.Pattern)
	if err != nil {
		return err
	}
	if !re.MatchString(value) {
		return fmt.Errorf("value %q does not match %s", value, s.Pattern)
	}
	return nil
}

// calVerLayout is the date part of the platform's CalVer version.
const calVerLayout = "2006.01.02"

// parseRequirement parses a requires.platform constraint: ">=YYYY.MM.DD".
func parseRequirement(req string) (time.Time, error) {
	date, ok := strings.CutPrefix(strings.TrimSpace(req), ">=")
	if !ok {
		return time.Time{}, fmt.Errorf("%q must be a minimum version, >=YYYY.MM.DD", req)
	}
	t, err := time.Parse(calVerLayout, strings.TrimSpace(date))
	if err != nil {
		return time.Time{}, fmt.Errorf("%q must be a minimum version, >=YYYY.MM.DD", req)
	}
	return t, nil
}

// CheckPlatform checks the cluster's platform version (cluster-vars'
// platform_version, written by bootstrap) against a requires.platform
// constraint, by CalVer date: same-day granularity, which is enough when an
// author names the date of the platform commit that introduced what they need.
// It never looks at the dctl running install, which may be newer than the
// cluster.
//
// A cluster bootstrapped by an unstamped dctl (`go run`, version "dev") passes
// with a warning: it runs a source checkout, whose date is unknown. One with no
// version at all predates component support and fails.
func CheckPlatform(requirement, clusterVersion string) (warning string, err error) {
	if requirement == "" {
		return "", nil
	}
	minimum, err := parseRequirement(requirement)
	if err != nil {
		return "", err
	}
	switch {
	case clusterVersion == "":
		return "", fmt.Errorf("the cluster does not record its platform version (requires.platform %s): "+
			"it was bootstrapped before components were supported; re-run bootstrap with a current dctl", requirement)
	case strings.HasPrefix(clusterVersion, "dev"):
		return fmt.Sprintf("the cluster was bootstrapped by an unstamped dctl (%q); requires.platform %s not checked",
			clusterVersion, requirement), nil
	}
	date, _, _ := strings.Cut(clusterVersion, "+")
	have, perr := time.Parse(calVerLayout, date)
	if perr != nil {
		return "", fmt.Errorf("cannot read the cluster's platform version %q as <YYYY.MM.DD>+g<rev>", clusterVersion)
	}
	if have.Before(minimum) {
		return "", fmt.Errorf("the cluster runs platform %s, but the component requires %s: "+
			"update the platform pin and re-run bootstrap", clusterVersion, requirement)
	}
	return "", nil
}

// Order sorts bundles so every component comes after the components it
// requires (Kahn's algorithm; ties keep name order). installed names the
// components already on the cluster, which satisfy a requirement without being
// in the set. A requirement that is neither, or a cycle, is an error.
func Order(bundles []Bundle, installed map[string]bool) ([]Bundle, error) {
	byName := map[string]Bundle{}
	for _, b := range bundles {
		n := b.Manifest.Metadata.Name
		if _, dup := byName[n]; dup {
			return nil, fmt.Errorf("component %q is given more than once", n)
		}
		byName[n] = b
	}
	pending := map[string]int{}         // unmet in-set requirements per component
	dependents := map[string][]string{} // requirement -> components waiting on it
	for _, b := range bundles {
		n := b.Manifest.Metadata.Name
		for _, req := range b.Manifest.Spec.Requires.Components {
			if _, inSet := byName[req]; inSet {
				pending[n]++
				dependents[req] = append(dependents[req], n)
				continue
			}
			if !installed[req] {
				return nil, fmt.Errorf("component %q requires component %q, which is neither being installed nor on the cluster", n, req)
			}
		}
	}
	var ready []string
	for _, b := range bundles {
		if pending[b.Manifest.Metadata.Name] == 0 {
			ready = append(ready, b.Manifest.Metadata.Name)
		}
	}
	slices.Sort(ready)
	out := make([]Bundle, 0, len(bundles))
	for len(ready) > 0 {
		n := ready[0]
		ready = ready[1:]
		out = append(out, byName[n])
		var freed []string
		for _, d := range dependents[n] {
			pending[d]--
			if pending[d] == 0 {
				freed = append(freed, d)
			}
		}
		ready = append(ready, freed...)
		slices.Sort(ready)
	}
	if len(out) < len(bundles) {
		var cycle []string
		for n, c := range pending {
			if c > 0 {
				cycle = append(cycle, n)
			}
		}
		slices.Sort(cycle)
		return nil, fmt.Errorf("components require each other in a cycle: %s", strings.Join(cycle, ", "))
	}
	return out, nil
}

// PlanEntry is one component a dry run would install, in order.
type PlanEntry struct {
	Component string `json:"component"`
	Revision  string `json:"revision"`
	Dir       string `json:"dir,omitempty"`
	// Artifact is the registry artifact a registry bundle installs from.
	Artifact string   `json:"artifact,omitempty"`
	Requires []string `json:"requires,omitempty"`
}

// Plan is what install would do without a cluster: every bundle validated (they
// were, to be loaded) and put in dependency order. A required component that is
// not among the bundles cannot be checked here, so it is assumed installed and
// listed in Assumed, for the real install to verify.
type Plan struct {
	Install []PlanEntry `json:"install"`
	Assumed []string    `json:"assumed_installed,omitempty"`
}

// DryRun builds the Plan for bundles.
func DryRun(bundles []Bundle) (Plan, error) {
	inSet := map[string]bool{}
	for _, b := range bundles {
		inSet[b.Manifest.Metadata.Name] = true
	}
	assumed := map[string]bool{}
	for _, b := range bundles {
		for _, req := range b.Manifest.Spec.Requires.Components {
			if !inSet[req] {
				assumed[req] = true
			}
		}
	}
	ordered, err := Order(bundles, assumed)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Install: []PlanEntry{}}
	for _, b := range ordered {
		plan.Install = append(plan.Install, PlanEntry{
			Component: b.Manifest.Metadata.Name, Revision: b.Manifest.Spec.Source.Revision,
			Dir: b.Dir, Requires: b.Manifest.Spec.Requires.Components,
		})
		if b.Remote != nil {
			plan.Install[len(plan.Install)-1].Artifact = b.Remote.String()
		}
	}
	for n := range assumed {
		plan.Assumed = append(plan.Assumed, n)
	}
	slices.Sort(plan.Assumed)
	return plan, nil
}

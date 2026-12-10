package digitalocean

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// LatestVersion asks DigitalOcean for its newest Kubernetes version.
const LatestVersion = "latest"

// VersionAPI lists the Kubernetes version slugs DigitalOcean offers, e.g.
// "1.34.1-do.2".
type VersionAPI interface {
	KubernetesVersions(ctx context.Context) ([]string, error)
}

var (
	// doSlug is a full DigitalOcean version slug, passed through untouched.
	doSlug = regexp.MustCompile(`^\d+\.\d+\.\d+-do\.\d+$`)
	// minorOf extracts major.minor from "v1.37.0", "1.37" or "1.37.0-do.1".
	minorOf = regexp.MustCompile(`^v?(\d+)\.(\d+)`)
)

// ResolveVersion maps a requested version to a DigitalOcean slug.
//
// requested is "" (use localDefault), "latest", a full slug, or a Kubernetes
// version ("v1.37.0", "1.37") matched by major.minor to DigitalOcean's newest
// patch/-do revision of that minor. localDefault is the version a local kind
// cluster runs; when it is also empty the result is "latest".
//
// A minor DigitalOcean does not offer is an error naming what it does offer
// when the caller asked for it. When it is only the local default (DigitalOcean
// trails upstream Kubernetes, so a fresh kind can be ahead), the newest version
// DigitalOcean has is used instead and warning says so.
func ResolveVersion(ctx context.Context, api VersionAPI, requested, localDefault string) (slug, warning string, err error) {
	defaulted := requested == ""
	if defaulted {
		requested = localDefault
	}
	if requested == "" || requested == LatestVersion {
		return LatestVersion, "", nil
	}
	if doSlug.MatchString(requested) {
		return requested, "", nil
	}
	want := minorOf.FindStringSubmatch(requested)
	if want == nil {
		return "", "", fmt.Errorf("unrecognised Kubernetes version %q (want a slug, \"latest\", or e.g. v1.37.0)", requested)
	}
	slugs, err := api.KubernetesVersions(ctx)
	if err != nil {
		return "", "", err
	}
	best, bestKey := "", []int(nil)
	for _, s := range slugs {
		have := minorOf.FindStringSubmatch(s)
		if have == nil || have[1] != want[1] || have[2] != want[2] {
			continue
		}
		if key := slugKey(s); best == "" || keyLess(bestKey, key) {
			best, bestKey = s, key
		}
	}
	if best != "" {
		return best, "", nil
	}
	if !defaulted {
		return "", "", fmt.Errorf("DigitalOcean offers no Kubernetes %s.%s (available: %s); pass --version latest or a slug",
			want[1], want[2], strings.Join(slugs, ", "))
	}
	return LatestVersion, fmt.Sprintf("DigitalOcean does not offer Kubernetes %s.%s yet (the local kind default); "+
		"using its newest version instead (available: %s)", want[1], want[2], strings.Join(slugs, ", ")), nil
}

// slugKey orders "1.34.1-do.2" as [1 34 1 2].
func slugKey(slug string) []int {
	var key []int
	for _, f := range regexp.MustCompile(`\d+`).FindAllString(slug, -1) {
		n, _ := strconv.Atoi(f)
		key = append(key, n)
	}
	return key
}

func keyLess(a, b []int) bool {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

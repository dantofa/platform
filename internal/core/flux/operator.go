package flux

import (
	"context"
	"fmt"
	"time"

	"github.com/dantofa/platform/internal/core/retry"
)

// The Flux controllers are installed and upgraded by the Flux Operator
// (controlplaneio-fluxcd/flux-operator) through a FluxInstance, not by `flux
// install`. That decouples the controller version from the bundled flux CLI,
// which nixpkgs pins and Renovate cannot see.
const (
	// OperatorVersion is the Flux Operator release bootstrap installs. Renovate
	// bumps it (a regex manager in .github/renovate.json5 matches the comment).
	//
	// renovate: datasource=github-releases depName=controlplaneio-fluxcd/flux-operator
	OperatorVersion = "v0.63.1"

	// DefaultFluxVersion is the FluxInstance distribution version: a range, not
	// an exact version, resolved against the Flux manifests embedded in the
	// operator image (no distribution artifact is set). So the controllers move
	// only when OperatorVersion does -- each bump a reviewed, CI-gated PR -- and
	// pick up the newest 2.x patch that operator release ships. A Flux major stays
	// a deliberate edit here.
	DefaultFluxVersion = "2.x"

	// FluxInstanceName is the one FluxInstance the operator manages; the
	// operator only accepts this name, and it is also what lets it take over a
	// Flux installed earlier by `flux install` in place.
	FluxInstanceName = "flux"
	// FluxNamespace is where the operator, the instance and the controllers live.
	FluxNamespace = "flux-system"

	fluxRegistry = "ghcr.io/fluxcd"
)

// fluxComponents are the controllers every cluster gets. The image-reflector and
// image-automation controllers are not a caller choice, so continuous image
// delivery is uniformly available on every cluster type. Each costs the same
// requests as any other controller (100m CPU / 64Mi memory), and a downstream
// still opts in per-app by declaring its own ImageRepository/ImagePolicy/
// ImageUpdateAutomation; installing the controllers only makes that possible.
var fluxComponents = []string{
	"source-controller",
	"kustomize-controller",
	"helm-controller",
	"notification-controller",
	"image-reflector-controller",
	"image-automation-controller",
}

// Waits on the install and on a requested reconcile, overridable by tests. The
// timeouts match the flux CLI's defaults for `install` and `reconcile`, the
// commands these replace.
var (
	installTimeout   = 5 * time.Minute
	reconcileTimeout = 5 * time.Minute
	pollInterval     = 2 * time.Second
)

// OperatorManifestURL is the operator's release install manifest (CRDs, RBAC,
// the Deployment, all in flux-system).
func OperatorManifestURL(version string) string {
	return "https://github.com/controlplaneio-fluxcd/flux-operator/releases/download/" + version + "/install.yaml"
}

// FluxInstance is the neutral spec of the FluxInstance bootstrap applies.
// RequestedAt is written to the ReconcileRequestAnnotation, so
// a wait can tell the operator's answer to this apply from a stale Ready left
// by an earlier one.
type FluxInstance struct {
	Version    string
	Registry   string
	Components []string
	// NetworkPolicy installs Flux's own NetworkPolicies in flux-system (ingress
	// only from inside it). Always on, as under `flux install`; stacks that reach
	// into flux-system (tofu-controller's source-access) are written against it.
	NetworkPolicy bool
	RequestedAt   string
}

// NewFluxInstance builds the instance spec: the fixed component set from the
// upstream registry, with Flux's network policies on. An empty version is
// DefaultFluxVersion. The other cluster settings are left to the operator's
// defaults, which match `flux install`'s (not multi-tenant, cluster.local).
func NewFluxInstance(version, requestedAt string) FluxInstance {
	if version == "" {
		version = DefaultFluxVersion
	}
	return FluxInstance{
		Version:       version,
		Registry:      fluxRegistry,
		Components:    append([]string(nil), fluxComponents...),
		NetworkPolicy: true,
		RequestedAt:   requestedAt,
	}
}

// OperatorInstaller is the cluster-side surface the Flux install needs,
// satisfied by the kube adapter. Each call is single-shot; InstallFlux owns the
// waiting and retrying.
type OperatorInstaller interface {
	// InstallOperator applies the operator's install manifest from url.
	InstallOperator(ctx context.Context, url string) error
	// OperatorReady reports whether the FluxInstance CRD is established and the
	// operator Deployment has rolled out, with a reason when it is not.
	OperatorReady(ctx context.Context) (bool, string, error)
	// ApplyFluxInstance creates or updates the FluxInstance.
	ApplyFluxInstance(ctx context.Context, inst FluxInstance) error
	// FluxInstanceReady reports whether the operator has handled the apply that
	// carried requestedAt and the instance is Ready, with its condition message
	// when it is not.
	FluxInstanceReady(ctx context.Context, requestedAt string) (bool, string, error)
}

// InstallFlux installs (or upgrades) the Flux Operator at OperatorVersion, waits
// for it to roll out, then applies the FluxInstance and waits until the
// controllers are Ready -- the point `flux install` used to return at, so the
// sources and roots bootstrap creates next have their CRDs and controllers.
//
// Waiting for the rollout before applying the instance makes an operator
// upgrade take effect now: the new operator handles the instance's fresh
// requestedAt, rather than the old one acknowledging it on its way out.
func InstallFlux(ctx context.Context, in OperatorInstaller, version string) error {
	url := OperatorManifestURL(OperatorVersion)
	if err := retry.Do(ctx, installTimeout, pollInterval, func() error {
		return in.InstallOperator(ctx, url)
	}); err != nil {
		return fmt.Errorf("install the Flux Operator %s: %w", OperatorVersion, err)
	}
	if err := waitReady(ctx, "the Flux Operator", installTimeout, in.OperatorReady); err != nil {
		return err
	}
	requestedAt := time.Now().UTC().Format(time.RFC3339Nano)
	if err := in.ApplyFluxInstance(ctx, NewFluxInstance(version, requestedAt)); err != nil {
		return fmt.Errorf("apply FluxInstance %s/%s: %w", FluxNamespace, FluxInstanceName, err)
	}
	return waitReady(ctx, "FluxInstance "+FluxNamespace+"/"+FluxInstanceName, installTimeout,
		func(ctx context.Context) (bool, string, error) { return in.FluxInstanceReady(ctx, requestedAt) })
}

// waitReady polls check until it reports ready or timeout elapses. A transient
// read error is retried (a managed API server drops connections); any other
// error ends the wait at once, since it would only repeat.
func waitReady(ctx context.Context, what string, timeout time.Duration, check func(context.Context) (bool, string, error)) error {
	deadline := time.Now().Add(timeout)
	var last string
	for {
		ok, reason, err := check(ctx)
		switch {
		case err == nil && ok:
			return nil
		case err == nil:
			last = reason
		case retry.Transient(err):
			last = err.Error()
		default:
			return fmt.Errorf("waiting for %s: %w", what, err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%s did not become ready within %s: %s", what, timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

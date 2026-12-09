package flux

import (
	"context"
	"time"
)

// ReconcileRequestAnnotation asks a Flux object (or the operator's FluxInstance)
// to reconcile now. Its value is an opaque token the reconciler echoes back in
// status.lastHandledReconcileAt once it has acted on that request -- what tells
// a wait the answer is to this request, not a Ready left by an earlier one.
const ReconcileRequestAnnotation = "reconcile.fluxcd.io/requestedAt"

// OCISourceReconciler requests and observes an on-demand reconcile of an
// OCIRepository in flux-system, on one specific cluster. Satisfied by the kube
// adapter.
type OCISourceReconciler interface {
	// RequestOCISourceReconcile sets the ReconcileRequestAnnotation to requestedAt.
	RequestOCISourceReconcile(ctx context.Context, name, requestedAt string) error
	// OCISourceReconciled reports whether the source has handled requestedAt and
	// is Ready, with its condition message when it is not.
	OCISourceReconciled(ctx context.Context, name, requestedAt string) (bool, string, error)
}

// ReconcileOCISource makes Flux re-pull the OCIRepository named name now and
// waits until it has: what `flux reconcile source oci` does, without the CLI.
// A source that does not exist fails the request at once.
func ReconcileOCISource(ctx context.Context, r OCISourceReconciler, name string) error {
	requestedAt := time.Now().UTC().Format(time.RFC3339Nano)
	if err := r.RequestOCISourceReconcile(ctx, name, requestedAt); err != nil {
		return err
	}
	return waitReady(ctx, "OCIRepository "+FluxNamespace+"/"+name, reconcileTimeout,
		func(ctx context.Context) (bool, string, error) { return r.OCISourceReconciled(ctx, name, requestedAt) })
}

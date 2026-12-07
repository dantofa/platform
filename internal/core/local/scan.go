package local

import (
	"context"
	"fmt"
)

// DefaultScanConcurrency is how many trivy-operator scan jobs kind runs at once.
// kind shares the developer's disk with its own etcd: the chart default (10)
// starved etcd and crash-looped the control plane during bootstrap.
const DefaultScanConcurrency = 2

// The ConfigMap the trivy-operator HelmRelease reads through an optional
// valuesFrom. Only a kind bootstrap writes it, so DOKS (and any cluster
// bootstrapped before it existed) keeps the chart defaults.
//
// It is a ConfigMap rather than a cluster-var on purpose: a substituted value
// needs the trivy Kustomization's postBuild, and on an upgrade that Kustomization
// reconciles the new release before its parent applies the new postBuild -- so
// the operator got the literal "${...}" and crash-looped. A missing optional
// ConfigMap only ever means "chart defaults".
const (
	ScanValuesNamespace = "trivy-system"
	ScanValuesName      = "trivy-scan-values"
	ScanValuesKey       = "values.yaml"
)

// ScanValuesApplier is the cluster-side surface ProvisionScanValues needs.
// Satisfied by the kube adapter.
type ScanValuesApplier interface {
	EnsureNamespace(ctx context.Context, name string) error
	ApplyConfigMap(ctx context.Context, namespace, name string, data map[string]string) error
}

// ScanValues renders kind's trivy-operator Helm values: concurrent scan jobs
// capped, and the built-in Trivy server on, so the jobs share the one
// vulnerability DB it holds instead of each downloading and unpacking its own.
func ScanValues(concurrency int) (map[string]string, error) {
	if concurrency < 1 {
		return nil, fmt.Errorf("scan concurrency must be at least 1, got %d", concurrency)
	}
	return map[string]string{
		ScanValuesKey: fmt.Sprintf("operator:\n  scanJobsConcurrentLimit: %d\n  builtInTrivyServer: true\n", concurrency),
	}, nil
}

// ProvisionScanValues writes the scan-values ConfigMap, creating its namespace
// first (the flux/cluster/trivy stack stays the namespace's declaring owner, as
// with velero).
func ProvisionScanValues(ctx context.Context, a ScanValuesApplier, concurrency int) error {
	data, err := ScanValues(concurrency)
	if err != nil {
		return err
	}
	if err := a.EnsureNamespace(ctx, ScanValuesNamespace); err != nil {
		return err
	}
	return a.ApplyConfigMap(ctx, ScanValuesNamespace, ScanValuesName, data)
}

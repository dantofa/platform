package flux

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeInstaller scripts the readiness answers of an operator install: each
// readiness call pops the next answer, and the last one repeats.
type fakeInstaller struct {
	events         []string
	operatorReady  []readyAnswer
	instanceReady  []readyAnswer
	applied        FluxInstance
	readyRequested string // the requestedAt FluxInstanceReady was asked about
}

type readyAnswer struct {
	ok     bool
	reason string
	err    error
}

func pop(answers *[]readyAnswer) (bool, string, error) {
	a := (*answers)[0]
	if len(*answers) > 1 {
		*answers = (*answers)[1:]
	}
	return a.ok, a.reason, a.err
}

func (f *fakeInstaller) InstallOperator(_ context.Context, url string) error {
	f.events = append(f.events, "install-operator:"+url)
	return nil
}

func (f *fakeInstaller) OperatorReady(context.Context) (bool, string, error) {
	f.events = append(f.events, "operator-ready?")
	return pop(&f.operatorReady)
}

func (f *fakeInstaller) ApplyFluxInstance(_ context.Context, inst FluxInstance) error {
	f.events = append(f.events, "apply-instance")
	f.applied = inst
	return nil
}

func (f *fakeInstaller) FluxInstanceReady(_ context.Context, requestedAt string) (bool, string, error) {
	f.events = append(f.events, "instance-ready?")
	f.readyRequested = requestedAt
	return pop(&f.instanceReady)
}

func fastInstallWaits(t *testing.T, timeout time.Duration) {
	t.Helper()
	oldInstall, oldReconcile, oldInterval := installTimeout, reconcileTimeout, pollInterval
	installTimeout, reconcileTimeout, pollInterval = timeout, timeout, time.Millisecond
	t.Cleanup(func() { installTimeout, reconcileTimeout, pollInterval = oldInstall, oldReconcile, oldInterval })
}

func TestInstallFluxWaitsForOperatorThenInstance(t *testing.T) {
	fastInstallWaits(t, time.Second)
	f := &fakeInstaller{
		// The operator is still rolling out on the first poll, and a dropped
		// connection on the instance poll must not end the wait.
		operatorReady: []readyAnswer{{reason: "Deployment rolling out"}, {ok: true}},
		instanceReady: []readyAnswer{{err: io.EOF}, {reason: "Reconciliation in progress"}, {ok: true}},
	}
	if err := InstallFlux(context.Background(), f, ""); err != nil {
		t.Fatalf("InstallFlux: %v", err)
	}
	want := []string{
		"install-operator:" + OperatorManifestURL(OperatorVersion),
		"operator-ready?", "operator-ready?",
		"apply-instance",
		"instance-ready?", "instance-ready?", "instance-ready?",
	}
	if !slices.Equal(f.events, want) {
		t.Fatalf("events = %v\nwant %v", f.events, want)
	}
	eq(t, f.applied.Version, DefaultFluxVersion)
	// The wait asks about this apply, not whatever Ready an earlier one left.
	if f.applied.RequestedAt == "" || f.readyRequested != f.applied.RequestedAt {
		t.Errorf("waited on requestedAt %q, applied %q", f.readyRequested, f.applied.RequestedAt)
	}
}

func TestInstallFluxPassesVersionThrough(t *testing.T) {
	fastInstallWaits(t, time.Second)
	f := &fakeInstaller{operatorReady: []readyAnswer{{ok: true}}, instanceReady: []readyAnswer{{ok: true}}}
	if err := InstallFlux(context.Background(), f, "2.10.1"); err != nil {
		t.Fatalf("InstallFlux: %v", err)
	}
	eq(t, f.applied.Version, "2.10.1")
}

func TestInstallFluxFailsFastOnDefinitiveError(t *testing.T) {
	fastInstallWaits(t, time.Hour)
	forbidden := errors.New("forbidden")
	f := &fakeInstaller{operatorReady: []readyAnswer{{err: forbidden}}}
	err := InstallFlux(context.Background(), f, "")
	if !errors.Is(err, forbidden) {
		t.Fatalf("expected the RBAC error, got %v", err)
	}
	if slices.Contains(f.events, "apply-instance") {
		t.Error("applied the instance although the operator never became ready")
	}
}

func TestInstallFluxTimeoutReportsLastReason(t *testing.T) {
	fastInstallWaits(t, 20*time.Millisecond)
	f := &fakeInstaller{
		operatorReady: []readyAnswer{{ok: true}},
		instanceReady: []readyAnswer{{reason: `version "9.x" not found`}},
	}
	err := InstallFlux(context.Background(), f, "9.x")
	if err == nil || !strings.Contains(err.Error(), `version "9.x" not found`) {
		t.Fatalf("expected a timeout carrying the instance's reason, got %v", err)
	}
}

func TestNewFluxInstance(t *testing.T) {
	inst := NewFluxInstance("", "now")
	eq(t, inst.Version, DefaultFluxVersion)
	eq(t, inst.Registry, "ghcr.io/fluxcd")
	eq(t, inst.RequestedAt, "now")
	if !inst.NetworkPolicy {
		t.Error("Flux's network policies must stay on (tofu-controller's source-access is written against them)")
	}
	// Image automation is installed everywhere, not a caller choice.
	for _, c := range []string{
		"source-controller", "kustomize-controller", "helm-controller",
		"notification-controller", "image-reflector-controller", "image-automation-controller",
	} {
		if !slices.Contains(inst.Components, c) {
			t.Errorf("components %v lack %s", inst.Components, c)
		}
	}
	// The spec owns a copy: editing it cannot change the next instance.
	inst.Components[0] = "edited"
	eq(t, NewFluxInstance("", "").Components[0], "source-controller")
}

func TestOperatorManifestURL(t *testing.T) {
	eq(t, OperatorManifestURL("v0.63.1"),
		"https://github.com/controlplaneio-fluxcd/flux-operator/releases/download/v0.63.1/install.yaml")
}

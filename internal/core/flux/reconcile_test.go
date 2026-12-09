package flux

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type fakeSourceReconciler struct {
	requestErr error
	answers    []readyAnswer
	requested  string // the requestedAt token written
	asked      string // the token the wait asked about
}

func (f *fakeSourceReconciler) RequestOCISourceReconcile(_ context.Context, _, requestedAt string) error {
	f.requested = requestedAt
	return f.requestErr
}

func (f *fakeSourceReconciler) OCISourceReconciled(_ context.Context, _, requestedAt string) (bool, string, error) {
	f.asked = requestedAt
	return pop(&f.answers)
}

func TestReconcileOCISourceWaitsForThisRequest(t *testing.T) {
	fastInstallWaits(t, time.Second)
	f := &fakeSourceReconciler{answers: []readyAnswer{
		{reason: "not handled yet"}, {err: io.EOF}, {ok: true},
	}}
	if err := ReconcileOCISource(context.Background(), f, "platform"); err != nil {
		t.Fatalf("ReconcileOCISource: %v", err)
	}
	if f.requested == "" || f.asked != f.requested {
		t.Errorf("waited on %q, requested %q", f.asked, f.requested)
	}
}

func TestReconcileOCISourceMissingSourceFailsAtOnce(t *testing.T) {
	fastInstallWaits(t, time.Hour)
	notFound := errors.New(`ocirepositories "platform" not found`)
	f := &fakeSourceReconciler{requestErr: notFound}
	if err := ReconcileOCISource(context.Background(), f, "platform"); !errors.Is(err, notFound) {
		t.Fatalf("expected the request error, got %v", err)
	}
	if f.asked != "" {
		t.Error("waited on a source whose reconcile request failed")
	}
}

func TestReconcileOCISourceTimeoutCarriesReason(t *testing.T) {
	fastInstallWaits(t, 20*time.Millisecond)
	f := &fakeSourceReconciler{answers: []readyAnswer{{reason: "failed to pull artifact"}}}
	err := ReconcileOCISource(context.Background(), f, "platform")
	if err == nil || !strings.Contains(err.Error(), "failed to pull artifact") {
		t.Fatalf("expected a timeout carrying the source's reason, got %v", err)
	}
}

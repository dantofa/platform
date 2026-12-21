package kube

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

func ociClient(objs ...runtime.Object) *Client {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ociRepositoryGVR: "OCIRepositoryList"}, objs...)
	return &Client{dyn: dyn}
}

func ociRepository() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetAPIVersion("source.toolkit.fluxcd.io/v1")
	obj.SetKind("OCIRepository")
	obj.SetNamespace("flux-system")
	obj.SetName("platform")
	obj.SetAnnotations(map[string]string{"keep": "me"})
	return obj
}

func TestRequestOCISourceReconcileAnnotates(t *testing.T) {
	c := ociClient(ociRepository())
	if err := c.RequestOCISourceReconcile(context.Background(), "platform", "now"); err != nil {
		t.Fatalf("RequestOCISourceReconcile: %v", err)
	}
	got, err := c.dyn.Resource(ociRepositoryGVR).Namespace("flux-system").Get(context.Background(), "platform", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ann := got.GetAnnotations()
	if ann[fluxcore.ReconcileRequestAnnotation] != "now" || ann["keep"] != "me" {
		t.Errorf("annotations = %v, want the request added and the rest kept", ann)
	}
}

func TestRequestOCISourceReconcileMissingSource(t *testing.T) {
	err := ociClient().RequestOCISourceReconcile(context.Background(), "platform", "now")
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound for a source that is not there, got %v", err)
	}
}

func TestOCISourceReconciled(t *testing.T) {
	src := ociRepository()
	src.SetGeneration(1)
	src.Object["status"] = map[string]any{
		"observedGeneration": int64(1), "lastHandledReconcileAt": "now",
		"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(1)}},
	}
	c := ociClient(src)
	if ok, msg, err := c.OCISourceReconciled(context.Background(), "platform", "now"); err != nil || !ok {
		t.Errorf("handled request: got (%v, %q, %v), want ready", ok, msg, err)
	}
	if ok, _, err := c.OCISourceReconciled(context.Background(), "platform", "later"); err != nil || ok {
		t.Errorf("unhandled request reported ready (err %v)", err)
	}
}

func TestCreateSourcesAreDeclarative(t *testing.T) {
	ctx := context.Background()
	c := &Client{dyn: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			gitRepositoryGVR: "GitRepositoryList", ociRepositoryGVR: "OCIRepositoryList",
		})}
	spec := fluxcore.SourceSpec{Name: "app", URL: "https://github.com/org/app", Revision: "main", SecretRef: "app-auth"}
	if err := c.CreateGitSource(ctx, spec); err != nil {
		t.Fatal(err)
	}
	// A later call without the credential strips it, rather than leaving the old one.
	spec.SecretRef = ""
	spec.Revision = "dev"
	if err := c.CreateGitSource(ctx, spec); err != nil {
		t.Fatal(err)
	}
	got, err := c.dyn.Resource(gitRepositoryGVR).Namespace("flux-system").Get(ctx, "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedMap(got.Object, "spec", "secretRef"); found {
		t.Error("secretRef survived a call that omitted it")
	}
	if branch, _, _ := unstructured.NestedString(got.Object, "spec", "ref", "branch"); branch != "dev" {
		t.Errorf("branch = %q, want dev", branch)
	}

	if err := c.CreateOCISource(ctx, fluxcore.SourceSpec{
		Name: "auth", URL: "oci://172.18.0.6:5000/auth", Revision: "latest", Insecure: true,
	}); err != nil {
		t.Fatal(err)
	}
	oci, err := c.dyn.Resource(ociRepositoryGVR).Namespace("flux-system").Get(ctx, "auth", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	insecure, _, _ := unstructured.NestedBool(oci.Object, "spec", "insecure")
	tag, _, _ := unstructured.NestedString(oci.Object, "spec", "ref", "tag")
	if !insecure || tag != "latest" {
		t.Errorf("OCIRepository spec = %v", oci.Object["spec"])
	}
}

func TestCreateOCISourcePinsDigestAndVerifies(t *testing.T) {
	ctx := context.Background()
	c := ociClient()
	digest := "sha256:" + strings.Repeat("ab", 32)
	if err := c.CreateOCISource(ctx, fluxcore.SourceSpec{
		Name: "auth", URL: "oci://ghcr.io/dantofa/auth", Revision: "ignored", Digest: digest,
		Verify: &fluxcore.KeylessIdentity{Issuer: "^issuer$", Subject: "^subject$"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := c.dyn.Resource(ociRepositoryGVR).Namespace("flux-system").Get(ctx, "auth", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ref, _, _ := unstructured.NestedStringMap(got.Object, "spec", "ref")
	if len(ref) != 1 || ref["digest"] != digest {
		t.Errorf("ref = %v, want only the digest", ref)
	}
	provider, _, _ := unstructured.NestedString(got.Object, "spec", "verify", "provider")
	ids, _, _ := unstructured.NestedSlice(got.Object, "spec", "verify", "matchOIDCIdentity")
	if provider != "cosign" || len(ids) != 1 {
		t.Fatalf("verify = %v", got.Object["spec"])
	}
	if id := ids[0].(map[string]any); id["issuer"] != "^issuer$" || id["subject"] != "^subject$" {
		t.Errorf("identity = %v", id)
	}
}

// A re-apply must not strip the controller's finalizer: without it, deleting
// the root skips Flux's garbage collection.
func TestReplaceKeepsFinalizers(t *testing.T) {
	ctx := context.Background()
	existing := ociRepository()
	existing.SetName("auth")
	existing.SetFinalizers([]string{"finalizers.fluxcd.io"})
	c := ociClient(existing)
	if err := c.CreateOCISource(ctx, fluxcore.SourceSpec{Name: "auth", URL: "oci://x/auth", Revision: "latest"}); err != nil {
		t.Fatal(err)
	}
	got, err := c.dyn.Resource(ociRepositoryGVR).Namespace("flux-system").Get(ctx, "auth", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if f := got.GetFinalizers(); len(f) != 1 || f[0] != "finalizers.fluxcd.io" {
		t.Fatalf("finalizers = %v", f)
	}
}

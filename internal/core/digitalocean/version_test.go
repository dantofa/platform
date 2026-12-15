package digitalocean

import (
	"context"
	"strings"
	"testing"
)

type fakeVersions []string

func (f fakeVersions) KubernetesVersions(context.Context) ([]string, error) { return f, nil }

func TestResolveVersion(t *testing.T) {
	offered := fakeVersions{"1.36.2-do.0", "1.37.1-do.0", "1.37.1-do.2", "1.37.0-do.5", "1.38.0-do.0"}
	for _, tc := range []struct {
		name, requested, local, want, wantErr, wantWarn string
	}{
		{name: "unstamped build keeps latest", want: "latest"},
		{name: "explicit latest wins over local", requested: "latest", local: "v1.37.0", want: "latest"},
		{name: "defaults to local minor, newest patch and revision", local: "v1.37.0", want: "1.37.1-do.2"},
		{name: "full slug passes through", requested: "1.30.0-do.0", local: "v1.37.0", want: "1.30.0-do.0"},
		{name: "minor request", requested: "1.36", local: "v1.37.0", want: "1.36.2-do.0"},
		{name: "default minor DO lacks falls back with warning", local: "v1.39.0", want: "latest", wantWarn: "does not offer Kubernetes 1.39"},
		{name: "requested minor DO lacks is an error", requested: "1.39", local: "v1.37.0", wantErr: "offers no Kubernetes 1.39"},
		{name: "garbage", requested: "stable", wantErr: "unrecognised"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, warn, err := ResolveVersion(context.Background(), offered, tc.requested, tc.local)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
			if (tc.wantWarn == "") != (warn == "") || !strings.Contains(warn, tc.wantWarn) {
				t.Fatalf("warning = %q, want containing %q", warn, tc.wantWarn)
			}
		})
	}
}

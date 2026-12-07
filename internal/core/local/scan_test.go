package local

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"testing"
)

type fakeScanApplier struct {
	namespaces []string
	configMaps map[string]map[string]string
	nsErr      error
}

func (f *fakeScanApplier) EnsureNamespace(_ context.Context, name string) error {
	if f.nsErr != nil {
		return f.nsErr
	}
	f.namespaces = append(f.namespaces, name)
	return nil
}

func (f *fakeScanApplier) ApplyConfigMap(_ context.Context, namespace, name string, data map[string]string) error {
	if f.configMaps == nil {
		f.configMaps = map[string]map[string]string{}
	}
	f.configMaps[namespace+"/"+name] = data
	return nil
}

func TestScanValues(t *testing.T) {
	cases := []struct {
		concurrency int
		want        string
		wantErr     bool
	}{
		{concurrency: DefaultScanConcurrency, want: "operator:\n  scanJobsConcurrentLimit: 2\n  builtInTrivyServer: true\n"},
		{concurrency: 10, want: "operator:\n  scanJobsConcurrentLimit: 10\n  builtInTrivyServer: true\n"},
		{concurrency: 0, wantErr: true},
		{concurrency: -1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.concurrency), func(t *testing.T) {
			got, err := ScanValues(tc.concurrency)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ScanValues(%d) = %v, want an error", tc.concurrency, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ScanValues(%d): %v", tc.concurrency, err)
			}
			if want := map[string]string{ScanValuesKey: tc.want}; !maps.Equal(got, want) {
				t.Fatalf("ScanValues(%d) = %q, want %q", tc.concurrency, got, want)
			}
		})
	}
}

func TestProvisionScanValues(t *testing.T) {
	f := &fakeScanApplier{}
	if err := ProvisionScanValues(context.Background(), f, 3); err != nil {
		t.Fatalf("ProvisionScanValues: %v", err)
	}
	if len(f.namespaces) != 1 || f.namespaces[0] != ScanValuesNamespace {
		t.Fatalf("namespaces ensured = %v, want [%s]", f.namespaces, ScanValuesNamespace)
	}
	got := f.configMaps[ScanValuesNamespace+"/"+ScanValuesName]
	if want := "operator:\n  scanJobsConcurrentLimit: 3\n  builtInTrivyServer: true\n"; got[ScanValuesKey] != want {
		t.Fatalf("ConfigMap %s = %q, want %q", ScanValuesKey, got[ScanValuesKey], want)
	}
}

func TestProvisionScanValuesRejectsBeforeWriting(t *testing.T) {
	f := &fakeScanApplier{}
	if err := ProvisionScanValues(context.Background(), f, 0); err == nil {
		t.Fatal("ProvisionScanValues(0) succeeded, want an error")
	}
	if len(f.namespaces) != 0 || len(f.configMaps) != 0 {
		t.Fatalf("wrote to the cluster despite invalid input: ns=%v cm=%v", f.namespaces, f.configMaps)
	}
}

func TestProvisionScanValuesNamespaceError(t *testing.T) {
	f := &fakeScanApplier{nsErr: errors.New("boom")}
	if err := ProvisionScanValues(context.Background(), f, 2); err == nil {
		t.Fatal("ProvisionScanValues succeeded despite a namespace error")
	}
	if len(f.configMaps) != 0 {
		t.Fatalf("applied the ConfigMap after the namespace failed: %v", f.configMaps)
	}
}

//go:build lookupcharts

// The real 1.8.187 charts (core-provider#697), which the repo does not fetch in tests:
//
//	helm pull oci://ghcr.io/krateo-platformops/charts/<name> --version 1.8.187   (each of the six)
//	LOOKUP_CHARTS_DIR=<dir with the .tgz files> go test -tags lookupcharts ./internal/composition/ \
//	  -run ChartUsesLookup_RealCharts -v -bench ArchiveFacts
package composition

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// LOOKUP_CHARTS_DIR is a directory of `helm pull` archives (<name>-1.8.187.tgz).
func TestChartUsesLookup_RealCharts(t *testing.T) {
	dir := os.Getenv("LOOKUP_CHARTS_DIR")
	if dir == "" {
		t.Fatal("LOOKUP_CHARTS_DIR unset")
	}
	for name, want := range map[string]bool{
		"audit-page": false, "dashboard-page": false, "observability-page": false, "portal-agents": false,
		"incidents-page": false, "portal": true,
	} {
		raw, err := os.ReadFile(filepath.Join(dir, name+"-1.8.187.tgz"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := archiveFacts(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%-20s Lookup=%v Tpl=%v", name, got.Lookup, got.Tpl)
		if got.Lookup != want {
			t.Errorf("%s: Lookup=%v, want %v", name, got.Lookup, want)
		}
	}
}

func BenchmarkArchiveFacts(b *testing.B) {
	dir := os.Getenv("LOOKUP_CHARTS_DIR")
	if dir == "" {
		b.Fatal("LOOKUP_CHARTS_DIR unset")
	}
	for _, name := range []string{"portal", "portal-agents"} {
		raw, err := os.ReadFile(filepath.Join(dir, name+"-1.8.187.tgz"))
		if err != nil {
			b.Fatal(err)
		}
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := archiveFacts(bytes.NewReader(raw)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

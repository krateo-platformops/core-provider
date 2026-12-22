package composition

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/plumbing/helm/getter"
)

const pinned846 = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// #846: an inspector that cannot render by digest is refused through the reason that already names
// version skew between core-provider's components: ChartRenderable=False/InspectorRejected.
func TestChartRenderableFailure_InspectorWithoutTheDigestCapability(t *testing.T) {
	err := fmt.Errorf("getting resources from chart-inspector: %w",
		&chartinspector.MissingCapabilityError{Capability: chartinspector.CapabilityChartDigest, Version: "2.13.100"})
	r, msg := chartRenderableFailure(fmt.Errorf("generating RBAC: %w", err))
	if r != conditionreason.ChartInspectorRejected {
		t.Fatalf("reason = %s, want %s", r, conditionreason.ChartInspectorRejected)
	}
	for _, want := range []string{"spec.chart.digest", "chart-digest", "2.13.100", "matching versions"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
}

// The scan of a pinned chart is by digest. A digest on a url the getter cannot pin is an error naming
// the pin, which proves the option reached the getter: without it this url would be fetched by version
// (and fail for another reason, or succeed).
func TestScanArchive_APinnedChartIsFetchedByDigestOrRefused(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	t.Setenv("HELM_CHART_CACHE_DIR", t.TempDir())
	s := newChartLookupScanner()
	_, err := s.scanArchive(context.Background(), chartIdent{URL: "https://127.0.0.1:9/x.tgz", Version: "1.0.0", Digest: pinned846}, nil, false)
	if !errors.Is(err, getter.ErrDigestUnsupported) {
		t.Fatalf("err = %v, want ErrDigestUnsupported: the digest did not reach the getter", err)
	}
	// Control: the same url without a pin is attempted by version (it cannot connect, but not for the pin).
	_, err = s.scanArchive(context.Background(), chartIdent{URL: "https://127.0.0.1:9/x.tgz", Version: "1.0.0"}, nil, false)
	if errors.Is(err, getter.ErrDigestUnsupported) || err == nil {
		t.Fatalf("control err = %v, want a fetch failure that is not a pin refusal", err)
	}
}

// usesLookup scans the chart this controller renders by ITS digest, and the definition's current chart
// (when it differs) by the definition's.
func TestUsesLookup_ScansEachChartByItsOwnDigest(t *testing.T) {
	s := newChartLookupScanner()
	var seen []chartIdent
	s.scan = func(_ context.Context, id chartIdent, _ *archive.Auth, _ bool) (chartFacts, error) {
		seen = append(seen, id)
		return chartFacts{}, nil
	}
	pkg := &archive.Info{URL: "oci://x/demo", Version: "0.3.47", ChartDigest: "sha256:old", DefinitionVersion: "0.3.48", DefinitionChartDigest: "sha256:new"}
	if _, err := s.usesLookup(context.Background(), pkg, nil); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0].Digest != "sha256:old" || seen[1].Digest != "sha256:new" || seen[0] == seen[1] {
		t.Errorf("scanned %+v, want each chart by its own digest", seen)
	}
}

// Every helm ActionConfig this controller builds (Observe, Create, Update) carries the digest of the
// chart it renders, so a pinned chart is fetched by digest at every site. This reads the source: it
// checks that each literal sets Digest from pkg.ChartDigest and that no new literal escapes the check,
// which is what a mention-level guard can do; the behaviour of a pinned fetch is the getter's (plumbing
// WithDigest) and is exercised through scanArchive above.
func TestEveryActionConfigCarriesThePin(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "composition.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(f, func(node ast.Node) bool {
		cl, ok := node.(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := cl.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ActionConfig" {
			return true
		}
		n++
		found := false
		for _, el := range cl.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Digest" {
				if v, ok := kv.Value.(*ast.SelectorExpr); ok && v.Sel.Name == "ChartDigest" {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("%s: an ActionConfig does not set Digest: pkg.ChartDigest", fset.Position(cl.Pos()))
		}
		return true
	})
	if n != 3 {
		t.Errorf("found %d ActionConfig literals, want 3 (Observe, Create, Update): a new site must carry the pin and be counted here", n)
	}
}

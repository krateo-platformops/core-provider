package rbacgrant

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
)

// pruneParityPath is docs/design/rbac-prune-parity.json from this package (go/<module>/internal/tools/<pkg>).
const pruneParityPath = "../../../../../docs/design/rbac-prune-parity.json"

type pruneParity struct {
	RuleVectors []struct {
		Rule      rbacv1.PolicyRule `json:"rule"`
		Canonical string            `json:"canonical"`
		Hash      string            `json:"hash"`
	} `json:"ruleVectors"`
	Rules map[string]rbacv1.PolicyRule `json:"rules"`
	Cases []pruneCase                  `json:"cases"`
}

type pruneCase struct {
	Name               string                     `json:"name"`
	Self               string                     `json:"self"`
	Ref                string                     `json:"ref"`
	Labels             []string                   `json:"labels"`
	Provenance         map[string]json.RawMessage `json:"provenance"`
	ForeignAnnotations map[string]string          `json:"foreignAnnotations"`
	FillerBytes        int                        `json:"fillerBytes"`
	Rules              []string                   `json:"rules"`
	Computed           []string                   `json:"computed"`
	Departing          bool                       `json:"departing"`
	Settle             bool                       `json:"settle"`
	Digest             string                     `json:"digest"`
	Liveness           map[string]string          `json:"liveness"`
	Want               struct {
		Rules       []string                   `json:"rules"`
		Removed     int                        `json:"removed"`
		Held        string                     `json:"held"`
		Reaped      []string                   `json:"reaped"`
		NoOwnerLeft bool                       `json:"noOwnerLeft"`
		Labels      []string                   `json:"labels"`
		Foreign     []string                   `json:"foreign"`
		Provenance  map[string]json.RawMessage `json:"provenance"`
	} `json:"want"`
}

func loadPruneParity(t *testing.T) pruneParity {
	t.Helper()
	raw, err := os.ReadFile(pruneParityPath)
	require.NoError(t, err)
	var f pruneParity
	require.NoError(t, json.Unmarshal(raw, &f))
	require.NotEmpty(t, f.RuleVectors, "the hash vectors are empty; this pin reads nothing")
	require.NotEmpty(t, f.Cases, "the prune table is empty; this pin reads nothing")
	return f
}

func (f pruneParity) names(t *testing.T, names []string) []rbacv1.PolicyRule {
	t.Helper()
	var out []rbacv1.PolicyRule
	for _, n := range names {
		r, ok := f.Rules[n]
		require.Truef(t, ok, "rule %q is not in the table's rules", n)
		out = append(out, r)
	}
	return out
}

// annotationFor encodes a table provenance: a JSON string is stored verbatim, an object is encoded with the
// named rules hashed.
func (f pruneParity) annotationFor(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		C       string   `json:"c"`
		Rules   []string `json:"rules"`
		Settled string   `json:"settled"`
	}
	require.NoError(t, json.Unmarshal(raw, &o))
	return Provenance{C: o.C, Rules: RuleSet(f.names(t, o.Rules)), Settled: o.Settled}.Marshal()
}

func TestPruneMatchesTheParityTable(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	f := loadPruneParity(t)

	t.Run("rule hash vectors", func(t *testing.T) {
		for _, v := range f.RuleVectors {
			assert.Equal(t, v.Canonical, CanonicalRuleJSON(v.Rule))
			assert.Equal(t, v.Hash, RuleHash(v.Rule))
			assert.Len(t, v.Hash, 16)
		}
	})

	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			labels := map[string]string{}
			for _, u := range c.Labels {
				labels[OwnerLabelPrefix+u] = "true"
			}
			ann := map[string]string{}
			for k, v := range c.ForeignAnnotations {
				ann[k] = v
			}
			for u, raw := range c.Provenance {
				ann[ProvenanceKey(u)] = f.annotationFor(t, raw)
			}
			if c.FillerBytes > 0 {
				ann["filler.example/x"] = strings.Repeat("x", c.FillerBytes)
			}
			var live Liveness
			if c.Liveness != nil {
				live = func(_ context.Context, ref, uid string) (bool, error) {
					switch c.Liveness[uid] {
					case "alive":
						return true, nil
					case "dead":
						return false, nil
					}
					return false, fmt.Errorf("the liveness read of %s failed", ref)
				}
			}
			res := Plan(context.Background(), PlanInput{
				Self: c.Self, Ref: c.Ref, Labels: labels, Annotations: ann,
				Rules: f.names(t, c.Rules), Computed: f.names(t, c.Computed),
				Departing: c.Departing, Settle: c.Settle, Digest: c.Digest, Liveness: live,
			})

			assert.Equal(t, f.names(t, c.Want.Rules), res.Rules, "rules")
			assert.Equal(t, c.Want.Removed, res.Removed, "removed")
			assert.Equal(t, c.Want.Held, res.Held, "held")
			assert.Equal(t, c.Want.NoOwnerLeft, res.NoOwnerLeft, "noOwnerLeft")
			assert.ElementsMatch(t, c.Want.Reaped, res.Reaped, "reaped")

			var gotLabels []string
			for k := range res.Labels {
				gotLabels = append(gotLabels, strings.TrimPrefix(k, OwnerLabelPrefix))
			}
			sort.Strings(gotLabels)
			want := append([]string(nil), c.Want.Labels...)
			sort.Strings(want)
			assert.Equal(t, orEmptyStrings(want), orEmptyStrings(gotLabels), "owner labels")

			wantAnn := map[string]string{}
			for u, raw := range c.Want.Provenance {
				wantAnn[ProvenanceKey(u)] = f.annotationFor(t, raw)
			}
			gotAnn := map[string]string{}
			for k, v := range res.Annotations {
				if strings.HasPrefix(k, ProvenanceAnnotationPrefix) {
					gotAnn[k] = v
				}
			}
			assert.Equal(t, wantAnn, gotAnn, "provenance annotations")
			for _, k := range c.Want.Foreign {
				assert.Equal(t, c.ForeignAnnotations[k], res.Annotations[k], "foreign annotation %s kept", k)
			}
			if c.FillerBytes > 0 {
				assert.Equal(t, strings.Repeat("x", c.FillerBytes), res.Annotations["filler.example/x"], "never truncated")
			}
		})
	}
}

func orEmptyStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func TestParsePruneModeRefusesEverythingElse(t *testing.T) {
	for in, want := range map[string]PruneMode{"": PruneOff, "off": PruneOff, "report": PruneReport, "on": PruneOn} {
		got, err := ParsePruneMode(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, bad := range []string{"ON", "true", "enabled", "write", " on", "report "} {
		_, err := ParsePruneMode(bad)
		assert.Error(t, err, "%q", bad)
	}
	assert.True(t, PruneOn.Writes())
	assert.False(t, PruneReport.Writes())
	assert.False(t, PruneOff.Writes())
}

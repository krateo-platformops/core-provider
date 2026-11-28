package generation

import (
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func untypedOld() apiextensionsv1.JSONSchemaProps {
	return apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptrTrue()}
}
func untypedNew() apiextensionsv1.JSONSchemaProps {
	return apiextensionsv1.JSONSchemaProps{XPreserveUnknownFields: ptrTrue()}
}

func listOf(item apiextensionsv1.JSONSchemaProps) apiextensionsv1.JSONSchemaProps {
	return apiextensionsv1.JSONSchemaProps{Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &item}}
}

// #686, krateo-057's rds-chart: defaults AND provable loosenings together. Once defaults are set
// aside the remainder must be provably looser; anything else keeps the allowlist's verdict.
func TestCompareSpec_DefaultsAndLoosening(t *testing.T) {
	// base has a defaulted field in served/generated; the case adds the second difference.
	withDefault := func(def string, extra map[string]apiextensionsv1.JSONSchemaProps) apiextensionsv1.JSONSchemaProps {
		props := map[string]apiextensionsv1.JSONSchemaProps{"n": {Type: "integer"}}
		if def != "" {
			props["n"] = apiextensionsv1.JSONSchemaProps{Type: "integer", Default: dflt(def)}
		}
		for k, v := range extra {
			props[k] = v
		}
		return obj(props)
	}
	cases := []struct {
		name        string
		served, gen apiextensionsv1.JSONSchemaProps
		wantSafe    bool
		wantDefOnly bool
		wantMixed   bool
		wantBlocker string
	}{
		{"defaults + items.type removed",
			withDefault("", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedOld())}),
			withDefault("1", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedNew())}), true, false, true, ""},
		{"loosening only (unchanged)",
			withDefault("", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedOld())}),
			withDefault("", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedNew())}), true, false, false, ""},
		{"defaults only (unchanged)",
			withDefault("", nil), withDefault("1", nil), true, true, false, ""},
		{"defaults + type changed",
			withDefault("", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedOld()), "s": {Type: "integer"}}),
			withDefault("1", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedNew()), "s": {Type: "string"}}), false, false, false, "spec.properties.s.type"},
		{"defaults + required added",
			withDefault("", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedOld())}),
			func() apiextensionsv1.JSONSchemaProps {
				s := withDefault("1", map[string]apiextensionsv1.JSONSchemaProps{"l": listOf(untypedNew())})
				s.Required = []string{"n"}
				return s
			}(), false, false, false, "spec.required"},
		{"defaults + enum added",
			withDefault("", map[string]apiextensionsv1.JSONSchemaProps{"s": str()}),
			withDefault("1", map[string]apiextensionsv1.JSONSchemaProps{"s": {Type: "string", Enum: enumOf("a", "b")}}), false, false, false, "spec.properties.s.enum"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := CompareSpec(specCRD("v1", c.served), specCRD("v1", c.gen))
			if err != nil {
				t.Fatal(err)
			}
			if d.Looser() != c.wantSafe || d.DefaultsOnly != c.wantDefOnly || d.DefaultsAndLooser != c.wantMixed {
				t.Fatalf("safe=%v defaultsOnly=%v mixed=%v, want %v %v %v (%v)", d.Looser(), d.DefaultsOnly, d.DefaultsAndLooser, c.wantSafe, c.wantDefOnly, c.wantMixed, d.NotLooser)
			}
			if c.wantBlocker != "" {
				joined := strings.Join(d.NotLooser, "|")
				if !strings.Contains(joined, c.wantBlocker) {
					t.Fatalf("NotLooser %q does not name %s", joined, c.wantBlocker)
				}
				if strings.Contains(joined, ".default") {
					t.Fatalf("NotLooser still carries default noise: %q", joined)
				}
			}
		})
	}
}

// rds-chart's real shape (krateo-057, chart 1.10.0): five `items` nodes lose `type: object`, a
// handful of defaults are added, and one default changes from [] to the DB* kinds.
func TestCompareSpec_RdsChartShape(t *testing.T) {
	deployment := func(item apiextensionsv1.JSONSchemaProps, def string) apiextensionsv1.JSONSchemaProps {
		mk := func() apiextensionsv1.JSONSchemaProps {
			l := listOf(item)
			if def != "" {
				l.Default = dflt(def)
			}
			return l
		}
		return obj(map[string]apiextensionsv1.JSONSchemaProps{
			"extraEnvVars": mk(), "extraVolumeMounts": mk(), "extraVolumes": mk(), "tolerations": mk(),
			"replicas": {Type: "integer"},
		})
	}
	served := obj(map[string]apiextensionsv1.JSONSchemaProps{
		"deployment": deployment(untypedOld(), ""),
		"image":      obj(map[string]apiextensionsv1.JSONSchemaProps{"pullSecrets": listOf(untypedOld())}),
		"reconcile": obj(map[string]apiextensionsv1.JSONSchemaProps{
			"resources": {Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{Type: "string"}}, Default: dflt(`[]`)},
		}),
	})
	gen := obj(map[string]apiextensionsv1.JSONSchemaProps{
		"deployment": deployment(untypedNew(), `[]`),
		"image": obj(map[string]apiextensionsv1.JSONSchemaProps{"pullSecrets": func() apiextensionsv1.JSONSchemaProps {
			l := listOf(untypedNew())
			l.Default = dflt(`[]`)
			return l
		}()}),
		"reconcile": obj(map[string]apiextensionsv1.JSONSchemaProps{
			"resources": {Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{Type: "string"}}, Default: dflt(`["DBCluster","DBInstance"]`)},
		}),
	})
	d, err := CompareSpec(specCRD("v1-10-0", served), specCRD("v1-10-0", gen))
	if err != nil {
		t.Fatal(err)
	}
	if !d.Looser() || !d.DefaultsAndLooser || d.DefaultsOnly || len(d.NotLooser) != 0 {
		t.Fatalf("rds-chart shape: looser=%v mixed=%v defaultsOnly=%v notLooser=%v, want a safe mixed difference", d.Looser(), d.DefaultsAndLooser, d.DefaultsOnly, d.NotLooser)
	}
	// The same fixture with one real tightening hidden among the defaults stays frozen.
	gen2 := gen.DeepCopy()
	p := gen2.Properties["deployment"].Properties["replicas"]
	p.Type = "string"
	gen2.Properties["deployment"].Properties["replicas"] = p
	d, err = CompareSpec(specCRD("v1-10-0", served), specCRD("v1-10-0", *gen2))
	if err != nil {
		t.Fatal(err)
	}
	if d.Looser() || len(d.NotLooser) != 1 || !strings.Contains(d.NotLooser[0], "replicas.type") {
		t.Fatalf("a type change next to the rds-chart differences must be the one blocker: looser=%v %v", d.Looser(), d.NotLooser)
	}
}

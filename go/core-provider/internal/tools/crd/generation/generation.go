package generation

import (
	"crypto/sha256"
	"encoding/hex"
	encjson "encoding/json"
	"fmt"
	"sync"
	"sync/atomic"

	_ "embed"

	clientsetscheme "k8s.io/client-go/kubernetes/scheme"

	"k8s.io/apimachinery/pkg/runtime/serializer/json"

	"github.com/krateo-platformops/plumbing/conditions"
	"github.com/krateo-platformops/plumbing/crdgen"
	hasher "github.com/krateo-platformops/plumbing/kubeutil/hasher"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// crdgen.GenerateWithDiagnostics transpiles the chart schema to a CRD in-process (plumbing's direct
// transpiler; the controller-gen / `go mod tidy` / `go run` toolchain path it replaced is gone, and
// nothing here shells out). Observe still calls it on EVERY CompositionDefinition reconcile purely to
// diff the desired CRD against the live one, and a transpile of a large chart schema is not free,
// so the call site keeps two things:
//   - memoize by the (effective spec+status schema, gvk) digest so the transpile runs once per
//     distinct schema instead of once per Observe (the schema is stable across the vast majority
//     of reconciles), and
//   - serialize the cache-miss path so concurrent misses for the same schema on cold start do the
//     work once (the second worker finds the first one's result) instead of N times.
var (
	crdGenCache sync.Map   // digest string -> crdGenResult (generated CRD manifest AND its warnings)
	crdGenMu    sync.Mutex // serializes the cache-miss transpile so concurrent misses do the work once
	// crdGenRuns counts ACTUAL transpiles, i.e. cache misses. It exists so the cache can
	// be tested by observing the thing it is meant to prevent, instead of by timing two calls and
	// inferring a cache hit from the second being faster. That inference is not sound: the
	// transpile of a small schema costs well under a millisecond, so the two durations are noise
	// and the comparison flips on an unrelated GC pause. It did, intermittently, on CI and locally.
	crdGenRuns atomic.Int64
)

func crdGenKey(specSchema, statusSchema []byte, values map[string]any, gvk schema.GroupVersionKind) (string, error) {
	h := sha256.New()
	h.Write(specSchema)
	h.Write([]byte{0})
	h.Write(statusSchema)
	fmt.Fprintf(h, "\x00%s", gvk.String())
	if values != nil { // nil and an empty map differ for crdgen, and so for the key
		vb, err := encjson.Marshal(values) // map keys are sorted: the same values hash the same
		if err != nil {
			return "", fmt.Errorf("hashing the chart's values for the generation cache: %w", err)
		}
		fmt.Fprintf(h, "\x00values\x00%s", vb)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

//go:embed statics/status.schema.json
var statusJsonSchema []byte

//go:embed statics/empty.schema.json
var emptyJsonSchema []byte

func SetServedStorage(crd *apiextensionsv1.CustomResourceDefinition, version string, served, storage bool) {
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Name == version {
			crd.Spec.Versions[i].Served = served
			crd.Spec.Versions[i].Storage = storage
		}
	}
}

// VacuumVersionName is the non-served, permissive storage version every multi-version composition
// CRD carries. Several served versions with narrow schemas share it, so an object written at any of
// them round-trips through storage without losing fields the others do not declare.
const VacuumVersionName = "vacuum"

// vacuumVersion returns the synthesized vacuum storage version. Synthesized rather than derived
// from a chart, which is what makes it the one version core-provider can recreate from nothing —
// see RestoreOrphanedVacuum.
//
// Single-sourced deliberately: AppendVersion and RestoreOrphanedVacuum must produce byte-identical
// versions, or a repaired CRD would differ from a freshly built one and each reconcile would fight
// the last.
func vacuumVersion() apiextensionsv1.CustomResourceDefinitionVersion {
	preserve := true
	return apiextensionsv1.CustomResourceDefinitionVersion{
		Name:    VacuumVersionName,
		Served:  false,
		Storage: true,
		Schema: &apiextensionsv1.CustomResourceValidation{
			OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
				Type:        "object",
				Description: "This is a vacuum version to storage different versions",
				Properties: map[string]apiextensionsv1.JSONSchemaProps{
					"apiVersion": {
						Type:        "string",
						Description: "APIVersion defines the versioned schema of this representation of an object. Servers should convert recognized schemas to the latest internal value, and may reject unrecognized values. More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources",
					},
					"kind": {
						Type: "string",
					},
					"metadata": {
						Type: "object",
					},
					"spec": {
						Type:                   "object",
						XPreserveUnknownFields: &preserve,
					},
					"status": {
						Type:                   "object",
						XPreserveUnknownFields: &preserve,
					},
				},
			},
		},
	}
}

// RestoreOrphanedVacuum re-adds the vacuum storage version when status.storedVersions still names
// it but spec.versions no longer does, and reports whether it changed the CRD (#207).
//
// # Why this condition and not "vacuum is missing"
//
// A missing vacuum is NOT damage. vacuum is injected only when a SECOND version is appended, so a
// CRD that has never been bumped legitimately has none: one version, simultaneously served and
// storage. Measured on krateo-057, 9 of 68 composition CRDs are in exactly that state and healthy.
// Repairing on absence alone would demote each of their only versions to storage:false and put
// vacuum into status.storedVersions, which the apiserver will not release without a storage
// migration — permanent damage to healthy objects, for a state that occurred zero times there.
//
// The damage is an ORPHANED stored version: objects encoded at a version the CRD no longer
// declares. Every read of the Kind then fails with "invalid group/version", and core-provider could
// not previously recover because the only vacuum injection site sits behind two "version not
// present" guards — so a CRD already carrying the version being reconciled was never repaired.
//
// vacuum is the only orphan this can fix, because its schema is synthesized rather than derived
// from a chart. An orphaned chart version cannot be reconstructed and is left alone.
//
// # The invariant this must not break
//
// The apiserver permits exactly one storage version. Re-adding vacuum with Storage:true therefore
// has to clear every other version's claim in the same object, which is why this does not simply
// append.
func RestoreOrphanedVacuum(crd *apiextensionsv1.CustomResourceDefinition) bool {
	if crd == nil {
		return false
	}
	storedVacuum := false
	for _, v := range crd.Status.StoredVersions {
		if v == VacuumVersionName {
			storedVacuum = true
			break
		}
	}
	if !storedVacuum {
		return false
	}
	for _, v := range crd.Spec.Versions {
		if v.Name == VacuumVersionName {
			return false // present and accounted for: nothing to repair
		}
	}

	crd.Spec.Versions = append(crd.Spec.Versions, vacuumVersion())
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Name != VacuumVersionName {
			crd.Spec.Versions[i].Storage = false
		}
	}
	return true
}

// AppendVersion appends the version of the toadd CRD to the crd CRD and sets the Storage and Served fields in the last version of the crd CRD.
func AppendVersion(crd apiextensionsv1.CustomResourceDefinition, toadd apiextensionsv1.CustomResourceDefinition) (*apiextensionsv1.CustomResourceDefinition, error) {
	for _, el2 := range toadd.Spec.Versions {
		exist := false
		vacuum := false
		for _, el1 := range crd.Spec.Versions {
			if el1.Name == el2.Name {
				exist = true
				break
			}
		}
		for _, el1 := range crd.Spec.Versions {
			if el1.Name == "vacuum" {
				vacuum = true
				break
			}
		}

		if !exist {
			crd.Spec.Versions = append(crd.Spec.Versions, el2)
			if !vacuum {
				crd.Spec.Versions = append(crd.Spec.Versions, vacuumVersion())
			}
			for i := range crd.Spec.Versions {
				// if different from vacuum served: false and storage: true
				if crd.Spec.Versions[i].Name != VacuumVersionName {
					crd.Spec.Versions[i].Served = true
					crd.Spec.Versions[i].Storage = false
				}
			}
		}
	}

	return &crd, nil
}

// RemoveStaleVersions removes the named non-vacuum versions from the CRD's spec.Versions.
// The "vacuum" storage version is NEVER removed (the apiserver forbids deleting the storage
// version, and it preserves all instances). The caller is responsible for the prunability
// predicate (no definition/instance references the version, and it is not the current served
// version); this is the pure mutation. Returns whether anything was actually removed.
func RemoveStaleVersions(crd *apiextensionsv1.CustomResourceDefinition, prune map[string]bool) bool {
	removed := false
	kept := make([]apiextensionsv1.CustomResourceDefinitionVersion, 0, len(crd.Spec.Versions))
	for _, v := range crd.Spec.Versions {
		if v.Name != "vacuum" && prune[v.Name] {
			removed = true
			continue
		}
		kept = append(kept, v)
	}
	crd.Spec.Versions = kept
	return removed
}

// compositionVersionColumn surfaces the served version an instance was written through — the
// krateo.io/composition-version label stamped by the version MutatingAdmissionPolicy (F9) / the
// owner-scoped migration (F5) — in `kubectl get <composition>` (#234B). The generated composition
// CRDs otherwise only show AGE/READY, so the version-per-instance is invisible. It reads empty on
// clusters where the stamping policy is not installed (the known policy-absence gap).
var compositionVersionColumn = apiextensionsv1.CustomResourceColumnDefinition{
	Name:     "VERSION",
	Type:     "string",
	JSONPath: `.metadata.labels.krateo\.io/composition-version`,
}

// AddCompositionVersionColumn adds the VERSION printer column to every served version of the CRD
// that does not already carry it. The non-served "vacuum" storage version is skipped (kubectl never
// lists it). Idempotent.
func AddCompositionVersionColumn(crd *apiextensionsv1.CustomResourceDefinition) {
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Name == "vacuum" {
			continue
		}
		has := false
		for _, c := range v.AdditionalPrinterColumns {
			if c.Name == compositionVersionColumn.Name {
				has = true
				break
			}
		}
		if !has {
			v.AdditionalPrinterColumns = append(v.AdditionalPrinterColumns, compositionVersionColumn)
		}
	}
}

func UpdateStatus(crd *apiextensionsv1.CustomResourceDefinition, version apiextensionsv1.CustomResourceDefinitionVersion) error {
	if version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
		return fmt.Errorf("CRD %s version %s schema is nil", crd.Name, version.Name)
	}
	newStatus := version.Schema.OpenAPIV3Schema.Properties["status"]

	// Update the status schema for all versions
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Schema != nil && crd.Spec.Versions[i].Schema.OpenAPIV3Schema != nil {
			crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"] = newStatus
		}
	}
	return nil
}
func Unmarshal(dat []byte) (*apiextensionsv1.CustomResourceDefinition, error) {
	s := json.NewYAMLSerializer(json.DefaultMetaFactory,
		clientsetscheme.Scheme,
		clientsetscheme.Scheme)

	res := &apiextensionsv1.CustomResourceDefinition{}
	_, _, err := s.Decode(dat, nil, res)
	return res, err
}

func GenerateCRD(specSchema []byte, gvk schema.GroupVersionKind) (*apiextensionsv1.CustomResourceDefinition, error) {
	g, err := GenerateCRDWithWarnings(specSchema, gvk)
	if err != nil {
		return nil, err
	}
	return g.CRD, nil
}

// Generated is a generated CRD together with what crdgen could not carry faithfully (#362).
type Generated struct {
	CRD *apiextensionsv1.CustomResourceDefinition
	// Warnings are crdgen's TYPED warnings for this CRD (plumbing v1.28.0). They come from the cache
	// together with the CRD, so a cache hit reports the same warnings as the run that produced it:
	// a durable signal computed from them must not turn clean just because generation was skipped.
	Warnings []crdgen.Warning
	// Fresh is true when crdgen actually ran for this call (a cache miss), i.e. the schema is new to
	// this process. It marks "this just happened", which is when an Event is worth emitting.
	Fresh bool
}

// GenerateCRDWithWarnings is GenerateCRD plus crdgen's warnings and whether generation ran.
//
// It generates from the schema alone: no values.yaml, so the generated rules read the raw CR. A caller
// that has a chart uses GenerateCRDWithValues, which is what every definition path does (#962).
func GenerateCRDWithWarnings(specSchema []byte, gvk schema.GroupVersionKind) (Generated, error) {
	return GenerateCRDWithValues(specSchema, nil, gvk)
}

// GenerateCRDWithValues is GenerateCRDWithWarnings for a chart: values is the chart's decoded root
// values.yaml (chart.SpecSchemaResult.Values), handed to crdgen as Options.ValuesDefaults so the generated
// rules are evaluated against the CR merged with values.yaml, as helm does, and the CRD is never stricter
// than a `helm install` of the same chart (#962). nil is exactly GenerateCRDWithWarnings. The cache is
// keyed on the values too, so a chart whose values.yaml changed is regenerated.
func GenerateCRDWithValues(specSchema []byte, values map[string]any, gvk schema.GroupVersionKind) (Generated, error) {
	res, fresh, err := generateCRD(specSchema, values, gvk, false)
	if err != nil {
		return Generated{}, fmt.Errorf("error generating CRD: %w", err)
	}
	crd, err := Unmarshal(res.manifest)
	if err != nil {
		return Generated{}, fmt.Errorf("error unmarshalling generated CRD: %w", err)
	}
	StampReportsReadiness(crd)
	return Generated{CRD: crd, Warnings: res.warnings, Fresh: fresh}, nil
}

// StampReportsReadiness puts the label krateo.io/reports-readiness: "true" (plumbing
// conditions.LabelReportsReadiness) on a composition CRD's own metadata, never on an object. It is the
// declaration that this kind's controller (the composition-dynamic-controller) EVENTUALLY writes
// status.observedGeneration or a Ready condition on EVERY composition of the kind, including one it
// rejects, so a reader that waits on the kind (the Helm 4 waiter in plumbing/helm4) may treat an object
// with neither as "not yet reconciled" instead of reading it by the kstatus default. The promise is
// pinned by the cdc's TestEnvtest_ReportsReadiness_*. It reports whether the CRD changed.
//
// Stamped after the cache read, not inside crdgen's cached manifest, so every caller of
// GenerateCRDWithWarnings gets it whatever the cache held.
func StampReportsReadiness(crd *apiextensionsv1.CustomResourceDefinition) bool {
	if crd.Labels[conditions.LabelReportsReadiness] == conditions.LabelReportsReadinessValue {
		return false
	}
	if crd.Labels == nil {
		crd.Labels = map[string]string{}
	}
	crd.Labels[conditions.LabelReportsReadiness] = conditions.LabelReportsReadinessValue
	return true
}

// SyncReportsReadiness makes live carry the readiness label when the desired CRD does, and nothing
// else. A CRD created before the label existed has no other difference from the generated one, so a
// labels-only difference must be a write or a cluster upgraded from an older version never gets the
// label. A desired CRD without the label (not one this generator produced) changes nothing, and a
// label already on live that desired does not carry is left alone. It reports whether live changed.
func SyncReportsReadiness(live, desired *apiextensionsv1.CustomResourceDefinition) bool {
	if desired.Labels[conditions.LabelReportsReadiness] != conditions.LabelReportsReadinessValue {
		return false
	}
	return StampReportsReadiness(live)
}

// crdGenResult is what the cache holds: the manifest AND its warnings, never one without the other.
type crdGenResult struct {
	manifest []byte
	warnings []crdgen.Warning
}

func (r crdGenResult) clone() crdGenResult {
	return crdGenResult{
		manifest: append([]byte(nil), r.manifest...),
		warnings: append([]crdgen.Warning(nil), r.warnings...),
	}
}

func StatusEqual(crd1, crd2 *apiextensionsv1.CustomResourceDefinition) (bool, error) {
	crdHasher := hasher.NewFNVObjectHash()
	i1 := 0

	searchFirstStatus := func(crd *apiextensionsv1.CustomResourceDefinition) int {
		for i, v := range crd.Spec.Versions {
			if v.Schema != nil && v.Schema.OpenAPIV3Schema != nil {
				if _, ok := v.Schema.OpenAPIV3Schema.Properties["status"]; ok {
					return i
				}
			}
		}
		return -1
	}
	i1 = searchFirstStatus(crd1)
	if i1 == -1 {
		return false, fmt.Errorf("CRD %s has no version with status property", crd1.Name)
	}
	err := crdHasher.SumHash(crd1.Spec.Versions[i1].Schema.OpenAPIV3Schema.Properties["status"])
	if err != nil {
		return false, fmt.Errorf("error hashing CRD status: %w", err)
	}
	genCRDHasher := hasher.NewFNVObjectHash()

	i2 := searchFirstStatus(crd2)
	if i2 == -1 {
		return false, fmt.Errorf("CRD %s has no version with status property", crd2.Name)
	}
	err = genCRDHasher.SumHash(crd2.Spec.Versions[i2].Schema.OpenAPIV3Schema.Properties["status"])
	if err != nil {
		return false, fmt.Errorf("error hashing generated CRD status: %w", err)
	}

	return crdHasher.GetHash() == genCRDHasher.GetHash(), nil
}

func GVKExists(crd *apiextensionsv1.CustomResourceDefinition, gvk schema.GroupVersionKind) bool {
	// Check if the CRD has the given GVK
	if crd.Spec.Group != gvk.Group {
		return false
	}
	if crd.Spec.Names.Kind != gvk.Kind {
		return false
	}

	for _, v := range crd.Spec.Versions {
		if v.Name == gvk.Version {
			return true
		}
	}
	return false
}

func GetGVRFromGeneratedCRD(specSchema []byte, gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	res, _, err := generateCRD(specSchema, nil, gvk, true)
	if err != nil {
		return schema.GroupVersionResource{}, fmt.Errorf("error generating CRD for GVR fallback: %w", err)
	}
	crd, err := Unmarshal(res.manifest)
	if err != nil {
		return schema.GroupVersionResource{}, fmt.Errorf("error unmarshalling generated CRD for GVR fallback: %w", err)
	}
	gvr := schema.GroupVersionResource{
		Group:    crd.Spec.Group,
		Version:  crd.Spec.Versions[0].Name,
		Resource: crd.Spec.Names.Plural,
	}
	return gvr, nil
}

func generateCRD(specSchema []byte, values map[string]any, gvk schema.GroupVersionKind, onlyMetadata bool) (crdGenResult, bool, error) {
	// Read static status schema
	statusSchema := statusJsonSchema

	if onlyMetadata {
		values = nil // no spec schema, so nothing for values to be evaluated against
		specSchema = []byte(emptyJsonSchema)
		statusSchema = []byte(emptyJsonSchema)
	}

	// Normalize number|string unions before handing the schema to crdgen. A chart
	// values.schema.json expresses a Kubernetes quantity as a JSON-Schema union —
	// oneOf/anyOf of {type:number|integer} and {type:string} (e.g. the ACK ec2-chart's
	// resources.requests/limits.cpu/memory). A CRD cannot carry "a number or a string", so a
	// {number, string} union is rewritten to an untyped field (see normalizeIntOrStringUnions) and
	// the narrowing is enforced by the generated admission policy. A bare `type: number` is NOT
	// touched: it generates `type: number` with its format and default. Any other schema is
	// passed through untouched; the emptyJsonSchema no-ops here.
	specSchema = normalizeIntOrStringUnions(specSchema)

	// Cache/serialize the transpile (see the crdGenCache comment above). Key on the
	// EFFECTIVE schemas (post onlyMetadata substitution) so metadata-only calls collapse to one entry.
	key, err := crdGenKey(specSchema, statusSchema, values, gvk)
	if err != nil {
		return crdGenResult{}, false, err
	}
	if v, ok := crdGenCache.Load(key); ok {
		return v.(crdGenResult).clone(), false, nil
	}

	crdGenMu.Lock()
	defer crdGenMu.Unlock()
	// Another goroutine may have generated this identical CRD while we waited for the lock.
	if v, ok := crdGenCache.Load(key); ok {
		return v.(crdGenResult).clone(), false, nil
	}

	crdGenRuns.Add(1)
	res, warnings, err := crdgen.GenerateWithDiagnostics(crdgen.Options{
		Group:        gvk.Group,
		Version:      gvk.Version,
		Kind:         gvk.Kind,
		Managed:      true,
		Categories:   []string{"compositions", "comps"},
		SpecSchema:   specSchema,
		StatusSchema: statusSchema,
		// #962: the chart's values.yaml; nil leaves crdgen's output byte-identical.
		ValuesDefaults: values,
	})
	if err != nil {
		return crdGenResult{}, false, fmt.Errorf("generating crd: %w", err)
	}
	out := crdGenResult{manifest: res, warnings: warnings}
	crdGenCache.Store(key, out.clone())
	return out, true, nil
}

// normalizeIntOrStringUnions prepares the unions a chart's values.schema.json uses for a Kubernetes
// quantity or a number written either way: a oneOf/anyOf whose members are exactly {type:number|
// integer} and {type:string}, each a bare {"type": "..."}. crdgen cannot emit a structural field for
// a bare union, so the union is rewritten before generation:
//   - {number, string} (#776) becomes an UNTYPED field, x-kubernetes-preserve-unknown-fields with no
//     `type` and no CEL rule, which admits a number (0.001 included) and a string. The apiserver
//     cannot carry the narrower "a number or a string" in the CRD: a CEL rule on an untyped node is
//     refused ("unable to convert structural schema to CEL declarations", measured on 1.36), a
//     rule below an array's items or a map's values is over the cost budget by more than 100x, and
//     x-kubernetes-int-or-string refuses a float. That narrowing is enforced by a generated
//     ValidatingAdmissionPolicy instead (NumberOrStringPaths names its fields from the same schema).
//   - {integer, string} is left as it is: crdgen emits x-kubernetes-int-or-string for it natively,
//     which is exactly an integer or a string.
//
// Until #776 every such union was collapsed to `type: string`, so a chart's own values.yaml number
// (`threshold: 0.8`) was refused as invalid by the CRD generated from the chart's own schema.
// Every other schema construct is preserved. On any JSON parse/marshal error the original bytes are
// returned unchanged (fail-open: never make a schema that previously generated worse).
func normalizeIntOrStringUnions(specSchema []byte) []byte {
	var root interface{}
	if err := encjson.Unmarshal(specSchema, &root); err != nil {
		return specSchema
	}
	normalizeSchemaNode(root)
	out, err := encjson.Marshal(root)
	if err != nil {
		return specSchema
	}
	return out
}

// normalizeSchemaNode walks the decoded schema in place, collapsing int-or-string
// unions at any depth and then recursing into every remaining child.
func normalizeSchemaNode(node interface{}) {
	switch n := node.(type) {
	case map[string]interface{}:
		// A Kubernetes quantity in a chart values.schema.json is a JSON-Schema union —
		// oneOf/anyOf of {type:number|integer} and {type:string} (e.g. the ACK ec2-chart's
		// resources.requests/limits.cpu/memory). crdgen cannot turn a bare union it does not know
		// into a usable field, so a {number, string} union becomes an untyped field here (see
		// normalizeIntOrStringUnions); {integer, string} is crdgen's native int-or-string.
		for _, key := range []string{"oneOf", "anyOf"} {
			if raw, ok := n[key]; ok && isNumberOrStringUnion(raw) {
				delete(n, key)
				delete(n, "type")
				n["x-kubernetes-preserve-unknown-fields"] = true
			}
		}
		// The same decision for the other spelling of a union (#784): a `type` that is a JSON array
		// of two or more kinds (["string","number"], ["string","number","boolean"]). crdgen keeps the
		// first member and drops the rest, so the CRD refused a number or a boolean the chart and helm
		// accept. The node is untyped; the admission policy enforces the authored kinds
		// (NumberOrStringPaths records them from the same predicate, authoredUnionTypes).
		if _, ok := typeArrayUnion(n); ok {
			delete(n, "type")
			n["x-kubernetes-preserve-unknown-fields"] = true
			// `null` among the kinds needs no `nullable`: MEASURED, crdgen drops nullable on an untyped
			// node, and the apiserver prunes a null on a field that is not nullable before admission, so
			// a null is never a value here (the policy lists null_type only when authored, for a
			// null reaching it by another route).
		}
		// A bare `type: number` is NOT rewritten: the direct transpiler keeps `type: number` with its
		// `format` and `default`, and a number field is a number in the CRD, as it is in the chart's
		// values.schema.json. (Until this change it became `string` with `format` and `default`
		// deleted, a controller-gen-era workaround; a chart's `trialUsd: {type: number, default: 7.5}`
		// then lost its default and could only be sent as a string, which helm's own schema refuses.)
		for _, v := range n {
			normalizeSchemaNode(v)
		}
	case []interface{}:
		for _, v := range n {
			normalizeSchemaNode(v)
		}
	}
}

// isNumberOrStringUnion reports whether a oneOf/anyOf value is EXACTLY the two-member set
// {number, string}, each member a bare {"type": "..."}. Anything richer (extra keys, more members,
// nested constraints) is left untouched so real unions are preserved. {integer, string} is not one:
// crdgen turns it into x-kubernetes-int-or-string itself.
func isNumberOrStringUnion(raw interface{}) bool {
	arr, ok := raw.([]interface{})
	if !ok || len(arr) != 2 {
		return false
	}
	types := map[string]bool{}
	for _, e := range arr {
		m, ok := e.(map[string]interface{})
		if !ok || len(m) != 1 {
			return false
		}
		t, ok := m["type"].(string)
		if !ok {
			return false
		}
		types[t] = true
	}
	return types["string"] && types["number"]
}

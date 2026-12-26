package generation

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/itchyny/gojq"
	"github.com/krateo-platformops/plumbing/jqutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// StatusField is a decoupled description of one declared status property (from a
// CompositionDefinition's statusDataTemplate), used both to extend the generated status
// schema (InjectStatusFields) and to validate the declarations (ValidateStatusFields).
type StatusField struct {
	ForPath               string
	Expression            string
	Type                  string
	Schema                *apiextensionsv1.JSONSchemaProps
	PreserveUnknownFields bool
}

// reservedStatusFields are the baseline status properties the controller owns. A declared
// forPath must not collide with these on its top segment.
// Every entry here must also be declared in statics/status.schema.json, and vice versa: this list
// stops a blueprint colliding with a baseline field, while the schema is what makes the baseline
// field survive a write at all. A field in one and not the other is a silent defect in whichever
// direction it is missing — out of the schema, the apiserver prunes the controller's own write
// (#293, and observedGeneration before it); out of this list, a blueprint can declare a forPath
// that the controller then overwrites.
//
// TestBaselineStatusWritesAreAllReserved (internal/tools/crd) asserts the agreement, in all three
// directions. An earlier version of this comment cited "TestReservedStatusFieldsMatchSchema", which
// has never existed in this repo — and the arm it described, reserved -> schema, was in fact the one
// missing. A mutant (remove a field from the schema, leave it reserved) survived the whole package.
// Name a test only if you have just run it.
var reservedStatusFields = map[string]struct{}{
	"helmChartUrl":         {},
	"helmChartVersion":     {},
	"digest":               {},
	"previousDigest":       {},
	"managed":              {},
	"managedDigest":        {},
	"previousManagedCount": {},
	// #318. Three scalars so a consumer gets a DENOMINATOR instead of an inference. They are
	// always written when the rollup runs, including when nothing is unreadable, because an absent
	// field and a zero are indistinguishable in jq after `// 0` — so full coverage must be
	// readable as healthEvaluatedChildren == managedChildrenCount rather than as a missing key.
	//
	// Count-suffixed deliberately: status.managed already exists as an ARRAY, so a bare
	// `managedChildren` reads as iterable, and a jq path that expects an array and gets a number
	// does not error. The frontend session's correction, and it matches previousManagedCount above.
	"healthEvaluatedChildren": {},
	// #917: how many managed children the rollup classified healthy, for "N of M" against
	// managedChildrenCount. Written on every rollup, 0 included, so the controller overwrites it and a
	// blueprint mapping of the same name would be clobbered.
	"healthyChildrenCount":    {},
	"managedChildrenCount":    {},
	"unreadableChildrenCount": {},
	"unevaluatedChildren":     {},
	// The projected fields a pass left stale (Diego, 2026-11-16). Reserved because the controller
	// overwrites it on every projection; a blueprint mapping of the same name would be clobbered.
	"unrefreshedFields": {},
	// unstructured-runtime#188: the forPaths whose projection mapping failed this pass. Reserved for
	// the same reason as unrefreshedFields: the controller overwrites it on every projection.
	"failedFields": {},
	"conditions":   {},
	// When the composition was first Ready, written once by the cdc and never overwritten; what a projected
	// Degraded is checked against. Reserved so a statusDataTemplate cannot project over it.
	"firstReadyTime": {},
	// #925: when the first helm install started / first succeeded, written once by the cdc and never
	// overwritten. Reserved so a statusDataTemplate cannot project over them.
	"firstInstallStartedTime": {},
	"firstInstalledTime":      {},
	// #814: the grant digest of the release the cdc last left deployed. core-provider's granter prunes a
	// stale rule only when this equals its marker's digest. The cdc overwrites it, so a blueprint mapping of
	// the same name would be clobbered.
	"rbacDeployedDigest": {},
	// #964: the krateo.io/reconcile-requested-at token the last pass read, and when that pass wrote it. The cdc
	// sets and removes both in a pass's own status write; a blueprint mapping of the same name would be overwritten.
	"lastReconcileRequest":     {},
	"lastReconcileRequestTime": {},
	"observedGeneration":       {},
	// #843: the judged-annotations stamp; the controller sets and removes it with Ready (plumbing conditions.JudgedAnnotationsDigest).
	"observedAnnotationsDigest": {},
	// The resolved helm release name. Reserved as well as declared because a blueprint author
	// would reasonably reach for `releaseName` as a forPath, and the controller overwrites it on
	// every phase that resolves one -- the collision would present as a projected field that
	// silently takes the controller's value instead of the blueprint's.
	"releaseName": {},
	// #461: the in-flight helm operation (phase, startedAt, startedBy pod), so the next controller can
	// tell an operation still running from one whose starter died. Reserved because the controller
	// writes and clears it around every helm write.
	"helmOperation": {},
	// #1085: the fields that the chart's schema refused. Reserved because the controller sets and removes it with
	// ChartRenderable.
	"refusedValues": {},
	// #636: the durable record that the controller recovered a first install by itself. Reserved because
	// the controller owns it and nothing resets it.
	"installRecovery": {},
	// #636: the consecutive failed attempts of a first install, which Ready's InstallFailing is read from.
	"installFailures": {},
	// core-provider#498: the no-progress clock of each converging StatefulSet/DaemonSet/ReplicaSet child.
	// Reserved because the controller rewrites it on every rollup.
	"childProgress": {},
	// #669: the binary that made the last status write. Reserved because the controller rewrites it on
	// every status write; a blueprint mapping of the same name would be overwritten.
	"writtenBy": {},
	// docs/design/placement-status.md: written only by core-provider's compositionmirror, as a merge
	// patch of this key. Reserved because a blueprint forPath of the same name would be overwritten.
	"placement": {},
}

// ValidateStatusFields checks the declared status fields: non-empty forPath, no collision
// with a reserved baseline field, no duplicate forPaths, type/schema/preserveUnknownFields
// mutual exclusion, and that ${ jq } expressions parse. Errors are aggregated.
func ValidateStatusFields(fields []StatusField) error {
	seen := make(map[string]struct{}, len(fields))
	var errs []error
	for _, f := range fields {
		if f.ForPath == "" {
			errs = append(errs, fmt.Errorf("forPath is required"))
			continue
		}
		top := strings.SplitN(f.ForPath, ".", 2)[0]
		if _, bad := reservedStatusFields[top]; bad {
			errs = append(errs, fmt.Errorf("forPath %q collides with reserved baseline status field %q", f.ForPath, top))
		}
		if _, dup := seen[f.ForPath]; dup {
			errs = append(errs, fmt.Errorf("duplicate forPath %q", f.ForPath))
		}
		seen[f.ForPath] = struct{}{}

		if f.Schema != nil && f.PreserveUnknownFields {
			errs = append(errs, fmt.Errorf("forPath %q: schema and preserveUnknownFields are mutually exclusive", f.ForPath))
		}
		if f.Type != "" && (f.Schema != nil || f.PreserveUnknownFields) {
			errs = append(errs, fmt.Errorf("forPath %q: type cannot be combined with schema/preserveUnknownFields", f.ForPath))
		}

		if f.Expression == "" {
			errs = append(errs, fmt.Errorf("forPath %q: expression is required", f.ForPath))
		} else if q, ok := jqutil.MaybeQuery(f.Expression); ok {
			if _, err := gojq.Parse(q); err != nil {
				errs = append(errs, fmt.Errorf("forPath %q: invalid jq expression: %w", f.ForPath, err))
			}
		}
	}
	return errors.Join(errs...)
}

// InjectStatusFields adds each declared field as a (possibly nested) property under the
// status schema of every version of crd, so the controller's writes survive status
// subresource pruning. It is additive and deterministic; call ValidateStatusFields first.
func InjectStatusFields(crd *apiextensionsv1.CustomResourceDefinition, fields []StatusField) error {
	if len(fields) == 0 {
		return nil
	}
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		if v.Schema.OpenAPIV3Schema.Properties == nil {
			v.Schema.OpenAPIV3Schema.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
		}
		status := v.Schema.OpenAPIV3Schema.Properties["status"]
		if status.Type == "" {
			status.Type = "object"
		}
		for _, f := range fields {
			updated, err := setPath(status, strings.Split(f.ForPath, "."), leafSchema(f))
			if err != nil {
				return fmt.Errorf("status field %q: %w", f.ForPath, err)
			}
			status = updated
		}
		v.Schema.OpenAPIV3Schema.Properties["status"] = status
	}
	return nil
}

// setPath sets leaf at the dotted path under node, creating intermediate object properties.
// JSONSchemaProps.Properties is a map of values, so the chain is rebuilt and re-assigned.
func setPath(node apiextensionsv1.JSONSchemaProps, segs []string, leaf apiextensionsv1.JSONSchemaProps) (apiextensionsv1.JSONSchemaProps, error) {
	if node.Properties == nil {
		node.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
	}
	if node.Type == "" {
		node.Type = "object"
	}
	seg := segs[0]
	if len(segs) == 1 {
		node.Properties[seg] = leaf
		return node, nil
	}
	child, ok := node.Properties[seg]
	if !ok {
		child = apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{}}
	}
	if child.Type != "" && child.Type != "object" {
		return node, fmt.Errorf("intermediate segment %q is not an object", seg)
	}
	updated, err := setPath(child, segs[1:], leaf)
	if err != nil {
		return node, err
	}
	node.Properties[seg] = updated
	return node, nil
}

// leafSchema builds the JSON schema for one field, in precedence order:
// Schema → preserve-unknown (explicit, or object/array without a Schema) → scalar Type →
// string fallback.
func leafSchema(f StatusField) apiextensionsv1.JSONSchemaProps {
	if f.Schema != nil {
		return *f.Schema
	}
	if f.PreserveUnknownFields || f.Type == "object" || f.Type == "array" {
		t := true
		return apiextensionsv1.JSONSchemaProps{XPreserveUnknownFields: &t}
	}
	if f.Type != "" {
		return apiextensionsv1.JSONSchemaProps{Type: f.Type}
	}
	return apiextensionsv1.JSONSchemaProps{Type: "string"}
}

// BaselineStatusProperties returns the status property names the baseline schema declares — the
// fields the CONTROLLER owns, as opposed to a blueprint's statusDataTemplate declarations.
//
// Exported so a test can assert the two hand-maintained lists agree: a field the cdc writes but
// this schema does not declare is PRUNED by the apiserver on every write, silently (#293, and
// observedGeneration before it). Nothing else makes them agree.
func BaselineStatusProperties() ([]string, error) {
	var doc struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal([]byte(statusJsonSchema), &doc); err != nil {
		return nil, fmt.Errorf("parsing the baseline status schema: %w", err)
	}
	names := make([]string, 0, len(doc.Properties))
	for n := range doc.Properties {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

// IsReservedStatusField reports whether name is a controller-owned baseline status field, i.e. one
// a blueprint's statusDataTemplate forPath must not collide with.
func IsReservedStatusField(name string) bool {
	_, ok := reservedStatusFields[name]
	return ok
}

// ReservedStatusFieldNames returns every reserved field name, sorted.
//
// Exported so a test can assert that each reserved field is DECLARED in statics/status.schema.json.
// IsReservedStatusField answers "is this one of them" and cannot enumerate, so without this the
// agreement test would need its own copy of the list — a fourth hand-maintained list, which is the
// problem rather than a check on it. An undeclared reserved field means the apiserver prunes the
// controller's own write (#293, #273), and that arm went unasserted while a comment here claimed
// otherwise.
func ReservedStatusFieldNames() []string {
	names := make([]string, 0, len(reservedStatusFields))
	for n := range reservedStatusFields {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

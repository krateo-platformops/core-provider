package rbacgrant

import (
	"fmt"
	"reflect"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
)

// FieldManager is the field manager of every write the granter makes. The cdc writes the same objects
// with a plain Update (manager "controller", operation Update), so the granter's Update is a second
// manager of the same kind and no managed-fields conflict exists between them.
const FieldManager = "core-provider-rbac-granter"

// OwnerLabelPrefix marks a derived RBAC object as belonging to a composition (#402). It is the cdc's
// (go/composition-dynamic-controller/internal/tools/rbac/owner.go): the key is the prefix plus the
// composition's UID and the value is "true". The granter reuses it unchanged, so a cdc and the granter
// that both write an object add the same key, and either can revoke by it. TestOwnerLabelMatchesTheCDC
// pins the literal to the cdc's source.
const OwnerLabelPrefix = "owner.composition.krateo.io/"

// OwnerLabelKey is the label key recording uid as an owner.
func OwnerLabelKey(uid types.UID) string { return OwnerLabelPrefix + string(uid) }

// HelmReleaseAnnotation is what helm stamps on every object it owns. The granter refuses to write to
// such an object: a later helm apply of that release would silently revert what it wrote.
const HelmReleaseAnnotation = "meta.helm.sh/release-name"

// UnionRules returns existing with every rule of want that existing does not already hold appended, and
// whether anything was appended. It NEVER removes or edits an existing rule: removing a stale rule is a
// separate stage (#814, provenance.go: Plan with Settle) that needs per-owner provenance, because an object
// shared by two compositions holds a union across owners. "Holds" is deep equality of the whole rule, as the
// cdc's applier decides, so the two writers converge on the same shape.
func UnionRules(existing, want []rbacv1.PolicyRule) ([]rbacv1.PolicyRule, bool) {
	out := append([]rbacv1.PolicyRule(nil), existing...)
	changed := false
	for _, w := range want {
		held := false
		for _, e := range out {
			if reflect.DeepEqual(e, w) {
				held = true
				break
			}
		}
		if !held {
			out = append(out, w)
			changed = true
		}
	}
	return out, changed
}

// UnionSubjects is UnionRules for a binding's subjects: a subject is added when no existing subject has
// the same kind, apiGroup, namespace and name; none is ever removed. Two subjects on one binding is how
// the granter keeps an older controller version's ServiceAccount alive while a newer one is added.
func UnionSubjects(existing, want []rbacv1.Subject) ([]rbacv1.Subject, bool) {
	out := append([]rbacv1.Subject(nil), existing...)
	changed := false
	for _, w := range want {
		held := false
		for _, e := range out {
			if e.Kind == w.Kind && e.APIGroup == w.APIGroup && e.Namespace == w.Namespace && e.Name == w.Name {
				held = true
				break
			}
		}
		if !held {
			out = append(out, w)
			changed = true
		}
	}
	return out, changed
}

// UnionLabels returns existing with every label of want set (want wins on a conflict) and whether that
// changed anything. Keys want lacks are kept: they include other owners' keys.
func UnionLabels(existing, want map[string]string) (map[string]string, bool) {
	out := make(map[string]string, len(existing)+len(want))
	for k, v := range existing {
		out[k] = v
	}
	changed := false
	for k, v := range want {
		if cur, ok := out[k]; !ok || cur != v {
			out[k] = v
			changed = true
		}
	}
	return out, changed
}

// OtherOwners counts the owner keys on labels other than uid's.
func OtherOwners(labels map[string]string, uid types.UID) int {
	own := OwnerLabelKey(uid)
	n := 0
	for k := range labels {
		if strings.HasPrefix(k, OwnerLabelPrefix) && k != own {
			n++
		}
	}
	return n
}

// OwnedName reports whether name is one the platform generates: "<release>-krateo-rbac". It is the
// safety predicate of every delete the granter makes: a chart cannot produce this suffix (it would have
// to be NAMED "krateo-rbac"), so an object without it is never the granter's to delete, whatever its
// labels say.
func OwnedName(name string) bool {
	return strings.HasSuffix(name, MarkerClusterRoleSuffix) && len(name) > len(MarkerClusterRoleSuffix)
}

// Marker is the commit marker of one grant.
type Marker struct {
	State   string
	Digest  string
	Message string
}

// Annotations is the marker as the annotation values. The message is omitted when empty, so a Granted
// marker carries no stale refusal text.
func (m Marker) Annotations() map[string]string {
	out := map[string]string{AnnotationGrantState: m.State, AnnotationGrantDigest: m.Digest}
	if m.Message != "" {
		out[AnnotationGrantMessage] = m.Message
	}
	return out
}

// Validate refuses a marker a reader could not use: an unknown state or a digest not in DigestFormat.
func (m Marker) Validate() error {
	if !ValidState(m.State) {
		return fmt.Errorf("grant state %q is neither %s nor %s", m.State, GrantStateGranted, GrantStateRefused)
	}
	if !ValidDigest(m.Digest) {
		return fmt.Errorf("grant digest %q is not a %s", m.Digest, DigestFormat)
	}
	return nil
}

// ApplyMarker sets m on annotations (nil allowed) and reports whether that changed anything. A message
// left over from an earlier Refused is removed when m has none.
func ApplyMarker(annotations map[string]string, m Marker) (map[string]string, bool) {
	out := make(map[string]string, len(annotations)+3)
	for k, v := range annotations {
		out[k] = v
	}
	changed := false
	for k, v := range m.Annotations() {
		if cur, ok := out[k]; !ok || cur != v {
			out[k] = v
			changed = true
		}
	}
	if m.Message == "" {
		if _, ok := out[AnnotationGrantMessage]; ok {
			delete(out, AnnotationGrantMessage)
			changed = true
		}
	}
	return out, changed
}

// Package secretreference says once what a rule of pullsecret would refuse, while the rule is in ModeReport.
package secretreference

import (
	"sync"

	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"k8s.io/apimachinery/pkg/types"
)

// EventReason is the reason of the Warning event on an object whose reference a rule would refuse.
const EventReason = "SecretReferenceWouldBeRefused"

// Text is what the event and the log line say. It names the reference and the conditions, never a value.
func Text(r *pullsecret.Refusal) string {
	return "With " + r.Rule.Setting + ` "on", ` + r.Error()
}

type reference struct {
	object types.NamespacedName
	rule   *pullsecret.Rule
	field  string
}

// Notices remembers what was last said about each reference, so that a reconcile that finds the same thing again
// says nothing. In memory: after a restart it is said once more. One per controller; nil says nothing.
type Notices struct {
	mu   sync.Mutex
	last map[reference]string
}

// NewNotices returns an empty Notices.
func NewNotices() *Notices { return &Notices{last: map[reference]string{}} }

// Say calls warn when rule's refusal of object's field is new or another one, and cleared when there was one and
// there is none any more.
func (n *Notices) Say(object types.NamespacedName, rule *pullsecret.Rule, field string, r *pullsecret.Refusal, warn func(text string), cleared func()) {
	if n == nil {
		return
	}
	text := ""
	if r != nil {
		text = Text(r)
	}
	k := reference{object, rule, field}
	n.mu.Lock()
	before := n.last[k]
	if text == "" {
		delete(n.last, k)
	} else {
		n.last[k] = text
	}
	n.mu.Unlock()
	switch {
	case text == before:
	case text == "":
		cleared()
	default:
		warn(text)
	}
}

// Forget drops what is known about an object that is gone.
func (n *Notices) Forget(object types.NamespacedName) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for k := range n.last {
		if k.object == object {
			delete(n.last, k)
		}
	}
}

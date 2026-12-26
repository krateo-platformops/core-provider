//go:build envtest

package composition

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"text/template"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// chainSteps797 walks err through Unwrap() error and Unwrap() []error, one line per node, with the
// dynamic type: the measurement behind core-provider#797.
func chainSteps797(err error) []string {
	var out []string
	var walk func(e error, depth int)
	walk = func(e error, depth int) {
		if e == nil {
			return
		}
		msg := e.Error()
		if len(msg) > 90 {
			msg = msg[:90] + "..."
		}
		out = append(out, fmt.Sprintf("%s%T: %s", strings.Repeat("  ", depth), e, msg))
		switch u := e.(type) {
		case interface{ Unwrap() error }:
			walk(u.Unwrap(), depth+1)
		case interface{ Unwrap() []error }:
			for _, c := range u.Unwrap() {
				walk(c, depth+1)
			}
		}
	}
	walk(err, 0)
	return out
}

func TestEnvtest_797_MeasureTheLookupErrorChain(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "chain797", getter636{ann: map[string]string{}})
	a.firstInstall(false)
	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.1", map[string]string{"lk.yaml": "{{- $x := lookup \"composition.krateo.io/v9-9-9\" \"Ghost\" \"\" \"\" }}\n"})
		g.version, g.definitionVersion = "0.1.1", "0.1.1"
	})
	_, err := a.h.Observe(a.e.ctx, a.get())
	if err == nil {
		t.Fatal("control: a lookup on an unserved version must fail the render")
	}
	for _, l := range chainSteps797(err) {
		t.Log(l)
	}
	// What the classifier stands on: the chain is typed all the way down, and only the GVK is text.
	var execErr template.ExecError
	if !errors.As(err, &execErr) || !apierrors.IsNotFound(err) {
		t.Fatalf("the typed chain (template.ExecError, NotFound StatusError) is gone: %v", err)
	}
	if !strings.Contains(execErr.Error(), "unable to get apiresource from unstructured: composition.krateo.io/v9-9-9, Kind=Ghost") {
		t.Fatalf("helm's GVK-bearing prefix changed: %v", execErr)
	}
}

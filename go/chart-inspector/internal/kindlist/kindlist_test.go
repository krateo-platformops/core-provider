package kindlist

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func env(mode, listed string) func(string) string {
	return func(k string) string { return map[string]string{ModeEnv: mode, ListedEnv: listed}[k] }
}

const twoKinds = `[{"apiGroups":[""],"resources":["pods"]},{"apiGroups":["apps"],"resources":["deployments"]}]`

func TestFromEnv(t *testing.T) {
	for _, mode := range []string{"", "off"} {
		if l, err := FromEnv(env(mode, "")); l != nil || err != nil {
			t.Errorf("%q: %v, %v, want no list", mode, l, err)
		}
	}
	for _, mode := range []string{"report", "on"} {
		l, err := FromEnv(env(mode, twoKinds))
		if err != nil {
			t.Fatal(err)
		}
		if l.On() != (mode == "on") || l.Len() != 2 || !l.Listed(schema.GroupResource{Group: "apps", Resource: "deployments"}) || l.Listed(schema.GroupResource{Resource: "deployments"}) {
			t.Errorf("%s: on=%v, %v", mode, l.On(), l.listed)
		}
	}
	for name, e := range map[string]func(string) string{"unknown mode": env("yes", twoKinds), "no list": env("on", ""), "empty list": env("on", "[]"), "no JSON": env("report", "pods")} {
		if _, err := FromEnv(e); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

type crds map[string]error

func (c crds) HasCRD(_ context.Context, k schema.GroupResource) (bool, error) {
	err, ok := c[k.String()]
	return ok && err == nil, err
}
func (crds) IsAggregated(context.Context, schema.GroupVersion) (bool, error) { return false, nil }

func TestReport(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	l, err := FromEnv(env("report", twoKinds))
	if err != nil {
		t.Fatal(err)
	}
	seen := []schema.GroupVersionResource{
		{Version: "v1", Resource: "pods"},
		{Group: "example.com", Version: "v1", Resource: "widgets"},
		{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"},
		{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"},
		{Group: "down.example.com", Version: "v1", Resource: "things"},
	}
	c := crds{"widgets.example.com": nil, "things.down.example.com": errors.New("no answer")}
	got, err := l.Report(context.Background(), c, "web 1.0.0", seen)
	want := schema.GroupResource{Group: "metrics.k8s.io", Resource: "pods"}
	if len(got) != 1 || got[0].Kind != want || !got[0].First || err == nil {
		t.Errorf("first render: %+v, %v, want %v once, and the error of the kind it could not look up", got, err, want)
	}
	if got, _ := l.Report(context.Background(), c, "web 1.0.0", seen); len(got) != 1 || got[0].First {
		t.Errorf("second render: %+v, want it again and not marked first", got)
	}
	if got, _ := l.Report(context.Background(), c, "web 1.1.0", seen); len(got) != 1 || !got[0].First {
		t.Errorf("another version of the chart: %+v, want it marked first", got)
	}
	on, _ := FromEnv(env("on", twoKinds))
	if got, _ := on.Report(context.Background(), c, "web 1.0.0", seen); got != nil {
		t.Errorf("mode on reports %+v", got)
	}
}

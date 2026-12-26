//go:build envtest

package composition

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// refusing answers every request for one object as the API server does when the right is missing.
type refusing struct {
	path  string
	on    *atomic.Bool
	count *atomic.Int32
	next  http.RoundTripper
}

func (r refusing) RoundTrip(req *http.Request) (*http.Response, error) {
	if !r.on.Load() || !strings.HasSuffix(req.URL.Path, r.path) {
		return r.next.RoundTrip(req)
	}
	r.count.Add(1)
	name := r.path[strings.LastIndex(r.path, "/")+1:]
	st := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, name, nil).ErrStatus
	st.Kind, st.APIVersion = "Status", "v1"
	body, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
}

// The counterpart of #1083: the chart no longer renders an object, and the controller may not read it. Whether it is
// gone isn't known, so the release keeps it, whether it is gone or not. With the right back, it settles in one pass.
// That Ready says nothing about it meanwhile is #1089.
func TestEnvtest_AnObjectThatCannotBeReadIsNotForgotten(t *testing.T) {
	e := start636(t)
	for ns, gone := range map[string]bool{"unreadable-gone": true, "unreadable-there": false} {
		t.Run(ns, func(t *testing.T) {
			a := e.arm(t, ns, getter636{ann: map[string]string{}, url: serveChart636(t, "0.1.0", map[string]string{
				"member.yaml": "{{- if lookup \"v1\" \"ConfigMap\" .Release.Namespace \"person\" }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: member\n  namespace: {{ .Release.Namespace }}\n{{- end }}\n"})})
			on, refused := &atomic.Bool{}, &atomic.Int32{}
			cfg := rest.CopyConfig(a.h.kubeconfig)
			cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
				return refusing{path: "/namespaces/" + ns + "/configmaps/member", on: on, count: refused, next: rt}
			})
			a.h.kubeconfig = cfg
			cms := e.kube.CoreV1().ConfigMaps(ns)
			if _, err := cms.Create(e.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "person"}}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			a.firstInstall(false)
			listed := func() bool {
				managed, _, _ := unstructured.NestedSlice(a.get().Object, "status", "managed")
				for _, m := range managed {
					if m.(map[string]any)["name"] == "member" {
						return true
					}
				}
				return false
			}
			if err := a.observe(); err != nil || !listed() || a.ready() != "True/Available" {
				t.Fatalf("control: err=%v listed=%v Ready %s", err, listed(), a.ready())
			}
			for _, n := range map[bool][]string{true: {"person", "member"}, false: {"person"}}[gone] {
				if err := cms.Delete(e.ctx, n, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			on.Store(true)
			for i := range 3 {
				err := a.observe()
				if !listed() || a.cm("member") == gone {
					t.Errorf("refused, pass %d: err=%v listed=%v exists=%v; want it listed and untouched", i, err, listed(), a.cm("member"))
				}
			}
			if refused.Load() == 0 {
				t.Fatal("nothing was refused, so nothing was tested")
			}
			on.Store(false)
			if err := a.observe(); err != nil {
				t.Fatalf("the right is back: %v", err)
			}
			if listed() || a.cm("member") || a.ready() != "True/Available" {
				t.Errorf("the right is back: listed=%v exists=%v Ready %s; want it gone and Ready", listed(), a.cm("member"), a.ready())
			}
		})
	}
}

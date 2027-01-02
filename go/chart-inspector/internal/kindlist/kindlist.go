// Package kindlist is the chart value chartInspector.kinds as chart-inspector sees it: which kinds its role names, and
// what a kind is that the role doesn't name.
package kindlist

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

// The environment, a CONTRACT with the chart (templates/chart-inspector/configmap.yaml).
const (
	// ModeEnv is chartInspector.kinds.mode; the chart leaves it out with off.
	ModeEnv = "CHART_INSPECTOR_KINDS_MODE"
	// ListedEnv holds the kinds of the list, as JSON: [{"apiGroups": [...], "resources": [...]}].
	ListedEnv = "CHART_INSPECTOR_KINDS_LISTED"
)

// List is the list with its mode. nil is mode off.
type List struct {
	on     bool
	listed map[schema.GroupResource]bool
	// reported holds what Report has already returned, so that a chart rendered every few minutes is logged once.
	reported sync.Map
}

// FromEnv reads the list. An unknown mode or a list that can't be read is an error: the process must not run with a
// rule nobody chose.
func FromEnv(getenv func(string) string) (*List, error) {
	mode := getenv(ModeEnv)
	switch mode {
	case "", "off":
		return nil, nil
	case "report", "on":
	default:
		return nil, fmt.Errorf("%s is %q, want off, report or on", ModeEnv, mode)
	}
	var rules []struct {
		APIGroups []string `json:"apiGroups"`
		Resources []string `json:"resources"`
	}
	if err := json.Unmarshal([]byte(getenv(ListedEnv)), &rules); err != nil {
		return nil, fmt.Errorf("reading %s: %w", ListedEnv, err)
	}
	l := &List{on: mode == "on", listed: map[schema.GroupResource]bool{}}
	for _, r := range rules {
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				l.listed[schema.GroupResource{Group: g, Resource: res}] = true
			}
		}
	}
	if len(l.listed) == 0 {
		return nil, fmt.Errorf("%s names no kind", ListedEnv)
	}
	return l, nil
}

// On reports whether the role is the list, so that a 403 can come from it.
func (l *List) On() bool { return l != nil && l.on }

// Len is the number of listed kinds.
func (l *List) Len() int { return len(l.listed) }

// Listed reports whether the chart's list names the kind.
func (l *List) Listed(k schema.GroupResource) bool { return l.listed[k] }

// Report returns, with mode report, the kinds of seen that the role would not allow with mode on: neither listed nor the
// kind of a CRD. first marks the ones not returned before for this chart. A kind that could not be looked up is left
// out: this pass says nothing about it, and the next one asks again.
func (l *List) Report(ctx context.Context, c Cluster, chart string, seen []schema.GroupVersionResource) (out []Unlisted, err error) {
	if l == nil || l.on {
		return nil, nil
	}
	done := map[schema.GroupResource]bool{}
	for _, gvr := range seen {
		k := gvr.GroupResource()
		if done[k] || l.Listed(k) {
			continue
		}
		done[k] = true
		crd, cerr := c.HasCRD(ctx, k)
		if cerr != nil {
			err = cerr
			continue
		}
		if crd {
			continue
		}
		_, again := l.reported.LoadOrStore(chart+" "+k.String(), true)
		out = append(out, Unlisted{Kind: k, First: !again})
	}
	return out, err
}

// Unlisted is a kind that mode on would not allow.
type Unlisted struct {
	Kind  schema.GroupResource
	First bool
}

// Cluster answers what a kind is that isn't listed.
type Cluster interface {
	// HasCRD reports whether a CRD defines the kind.
	HasCRD(ctx context.Context, k schema.GroupResource) (bool, error)
	// IsAggregated reports whether another API server serves the group and version.
	IsAggregated(ctx context.Context, gv schema.GroupVersion) (bool, error)
}

// ClusterFor asks the cluster of cfg. CRDs and APIServices are on the list, so both answers work with mode on.
func ClusterFor(cfg *rest.Config) (Cluster, error) {
	m, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	d, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return cluster{m, d}, nil
}

type cluster struct {
	meta metadata.Interface
	dyn  dynamic.Interface
}

var (
	crdGVR        = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	apiServiceGVR = schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}
)

func (c cluster) HasCRD(ctx context.Context, k schema.GroupResource) (bool, error) {
	if k.Group == "" {
		return false, nil // the core group has no CRDs
	}
	_, err := c.meta.Resource(crdGVR).Get(ctx, k.Resource+"."+k.Group, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (c cluster) IsAggregated(ctx context.Context, gv schema.GroupVersion) (bool, error) {
	u, err := c.dyn.Resource(apiServiceGVR).Get(ctx, gv.Version+"."+gv.Group, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, found, err := unstructured.NestedMap(u.Object, "spec", "service")
	return found, err
}

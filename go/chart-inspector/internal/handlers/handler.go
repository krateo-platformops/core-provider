package handlers

import (
	"log/slog"

	"github.com/krateo-platformops/chart-inspector/internal/kindlist"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type pluralizer interface {
	GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error)
}

type HandlerOptions struct {
	Log             *slog.Logger
	DynamicClient   dynamic.Interface
	KrateoNamespace string
	Plurarizer      pluralizer
	RestConfig      *rest.Config
	HelmClient      helmconfig.Client

	// CheckedChartsFile is the mounted list of charts whose own `fail` sentences may be shown
	// (internal/checkedcharts). Empty: none.
	CheckedChartsFile string

	// Version is the build version, the first field of every request's User-Agent.
	Version string
	// DynamicFor builds the dynamic client for ONE render from that render's copy of RestConfig, which
	// carries the render's User-Agent. nil falls back to DynamicClient, which carries whatever
	// User-Agent it was built with (the startup one). main sets it; a test that injects a fake
	// DynamicClient leaves it nil.
	DynamicFor func(*rest.Config) (dynamic.Interface, error)
	// Kinds is the list of kinds chart-inspector's role names (chartInspector.kinds); nil with mode off.
	Kinds *kindlist.List
}

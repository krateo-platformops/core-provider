package resources

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/krateo-platformops/chart-inspector/internal/handlers/resources"
	"github.com/krateo-platformops/chart-inspector/internal/kindlist"
	"github.com/krateo-platformops/chart-inspector/internal/telemetry"
	coreprovv1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/http/response"
	"github.com/krateo-platformops/plumbing/kubeutil/errortext"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// ReasonKindNotReadableYet marks the 503 for a render that needs a kind chart-inspector may not read yet: with
// chartInspector.kinds.mode on, core-provider adds the kinds of a CRD to chart-inspector's role within seconds of the
// CRD. It is no verdict on the chart, and the caller waits.
//
// A CONTRACT WITH THE CDC, pinned on both sides like ReasonValuesSchemaViolation. A caller that doesn't know it sees a
// 5xx, which it retries.
const ReasonKindNotReadableYet response.StatusReason = "KindNotReadableYet"

// unreadable is the answer for a request that the API server refused (403) because of the list of kinds. nil: the
// refusal has another cause, or there is no list (mode off and report), and the error is answered as it always was.
func unreadable(ctx context.Context, l *kindlist.List, c kindlist.Cluster, refused []schema.GroupVersionResource, cause error) *response.Status {
	if !l.On() {
		return nil
	}
	var waiting, gone, never []string
	for _, gvr := range refused {
		k := gvr.GroupResource()
		if l.Listed(k) {
			continue
		}
		crd, err := c.HasCRD(ctx, k)
		aggregated := false
		if err == nil && !crd {
			aggregated, err = c.IsAggregated(ctx, gvr.GroupVersion())
		}
		switch name := k.String(); {
		case aggregated:
			never = appendNew(never, name)
		case err == nil && !crd:
			gone = appendNew(gone, name)
		default: // it has a CRD, or the cluster could not say: no verdict on the chart
			waiting = appendNew(waiting, name)
		}
	}
	const setting = "chartInspector.kinds.additional of the core-provider chart"
	answer := func(code int, reason response.StatusReason, text string) *response.Status {
		st := response.New(code, errortext.NewError(text, cause))
		st.Reason = reason
		return st
	}
	switch {
	case len(never) > 0:
		return answer(http.StatusBadRequest, ReasonTemplateRefused, fmt.Sprintf(
			"chart-inspector may not read %s, which another API server serves; an admin names it in %s", strings.Join(never, ", "), setting))
	case len(waiting) > 0:
		return answer(http.StatusServiceUnavailable, ReasonKindNotReadableYet, fmt.Sprintf(
			"waiting until chart-inspector may read %s; core-provider gives it this right when the kind's CRD is there", strings.Join(waiting, ", ")))
	case len(gone) > 0:
		// A CRD that was just deleted, or a kind of a Kubernetes that is newer than the list.
		return answer(http.StatusServiceUnavailable, ReasonKindNotReadableYet, fmt.Sprintf(
			"chart-inspector may not read %s, and no CRD defines it; if Kubernetes itself serves it, an admin names it in %s", strings.Join(gone, ", "), setting))
	}
	return nil
}

func appendNew(l []string, s string) []string {
	if slices.Contains(l, s) {
		return l
	}
	return append(l, s)
}

// answerUnreadable writes unreadable's answer, and reports whether it did.
func (h *handler) answerUnreadable(ctx context.Context, w http.ResponseWriter, log *slog.Logger, cfg *rest.Config, refused []schema.GroupVersionResource, cause error) bool {
	if !h.Kinds.On() || len(refused) == 0 {
		return false
	}
	c, err := kindlist.ClusterFor(cfg)
	if err != nil {
		return false
	}
	st := unreadable(ctx, h.Kinds, c, refused, cause)
	if st == nil {
		return false
	}
	log.WarnContext(ctx, "the chart needs a kind that chart-inspector may not read", slog.String("reason", string(st.Reason)), slog.String("text", st.Message))
	response.Encode(w, st)
	return true
}

// reportUnlisted logs and counts, with mode report, the kinds this render read that mode on would not allow: the kind and
// the chart, never the name or the content of an object.
func (h *handler) reportUnlisted(ctx context.Context, log *slog.Logger, cfg *rest.Config, from *coreprovv1.ChartInfo, seen []resources.Resource) {
	if h.Kinds == nil || h.Kinds.On() {
		return
	}
	c, err := kindlist.ClusterFor(cfg)
	if err != nil {
		return
	}
	chart, version := chartName(from), from.Version
	gvrs := make([]schema.GroupVersionResource, 0, len(seen))
	for _, r := range seen {
		gvrs = append(gvrs, schema.GroupVersionResource{Group: r.Group, Version: r.Version, Resource: r.Resource})
	}
	unlisted, err := h.Kinds.Report(ctx, c, chart+" "+version, gvrs)
	if err != nil {
		log.WarnContext(ctx, "could not check every kind of this render against the list of kinds", slog.Any("err", errortext.With(errortext.Wrap(err, errortext.Object{}, ""), "reading the CRDs")))
	}
	for _, u := range unlisted {
		telemetry.CountUnlistedKind(ctx, chart, version, u.Kind.Group, u.Kind.Resource)
		if u.First {
			log.InfoContext(ctx, "the chart reads a kind that chartInspector.kinds.mode \"on\" would not allow",
				slog.String("chart", chart), slog.String("chartVersion", version), slog.String("group", u.Kind.Group), slog.String("resource", u.Kind.Resource))
		}
	}
}

// chartName is where the chart comes from, without a user or a password that somebody put into the address.
func chartName(c *coreprovv1.ChartInfo) string {
	address := c.Url
	if u, err := url.Parse(address); err != nil {
		address = "(address not readable)"
	} else {
		u.User, u.RawQuery = nil, ""
		address = u.String()
	}
	if c.Repo != "" {
		return address + " " + c.Repo
	}
	return address
}

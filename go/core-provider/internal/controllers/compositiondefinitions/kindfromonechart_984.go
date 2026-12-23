package compositiondefinitions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// KindFromOneChart (core-provider#984).
//
// The generated Kind comes from the chart's Chart.yaml `name` alone, so two definitions whose charts
// come from different sources but carry the same name share one Kind and one CRD. Nothing compares the
// sources: the second definition follows the first (controllerowner.go), or, for another version, adds
// its version to the same CRD. This condition makes it visible, on definitions created with kubectl or
// GitOps too, and changes nothing else: Ready, Update and every other pass are as they were (the
// condition is never an input to markUpdatePending or to ResourceUpToDate).
//
// A definition is compared only with the OLDER definitions of its Kind (olderDefinition, the order the
// controller owner is elected in), so every pair is judged once, by its younger member, and the
// oldest definition reads NoEarlierDefinition however many follow it.
//
// What is compared is what each definition recorded about the chart it READ (status.chart): never a
// fetch of the other's chart. "Cannot tell" (a sibling that has not recorded its chart, whose spec has
// changed since, or whose files could not be hashed) is its own Unknown reason and is never read as
// same or as different.

// maxKindFromOneChartMessage bounds the condition's message.
const maxKindFromOneChartMessage = 1024

// maxSourceInMessage bounds one chart source printed in the message.
const maxSourceInMessage = 256

// chartSourceDigest is the sha256 of the chart reference status.chart.contentDigest was read from:
// spec.chart's url, repo, version and digest, and nothing else (credentials never enter it). "" for a
// definition with no chart.
func chartSourceDigest(c *compositiondefinitionsv1alpha1.ChartInfo) string {
	if c == nil {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{c.Url, c.Repo, c.Version, c.Digest}, "\x00")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// chartSourceKey is the identity of where a chart comes from, without its version: the URL with its
// scheme and host in lower case, no credentials, query or fragment and no trailing slash, and the
// repo. For a .tgz URL the file name is dropped, because it names the version (foo-1.0.0.tgz) and the
// chart's name is the Kind both definitions already share. versions are the definition's OWN chart
// versions (status.chart.version, spec.chart.version): a path segment that is one of them, or v+one of
// them, or ends in "-"+one of them (a release folder 1.0.0, v1.0.0, foo-1.0.0), counts as "the version",
// and so does a tag (:1.0.0) at the end of an OCI reference; a digest (@sha256:...) names content, not a
// source, and is dropped. A segment that merely starts with a version (1.0.5 against 1.0) is not one.
func chartSourceKey(c *compositiondefinitionsv1alpha1.ChartInfo, versions ...string) string {
	if c == nil {
		return ""
	}
	src := chartSourceOf(cleanChartURL(c.Url, false), c.Repo) // one identity for both ways to write it (#1035)
	return neutraliseVersion(cleanChartURL(src.url, true), versions) + "\x00" + src.repo
}

const versionPlaceholder = "{version}"

func neutraliseVersion(u string, versions []string) string {
	i := strings.Index(u, "://")
	if i < 0 {
		return u
	}
	rest := u[i+3:]
	j := strings.Index(rest, "/")
	if j < 0 {
		return u
	}
	head, p := u[:i+3]+rest[:j], rest[j:]
	segs := strings.Split(p, "/")
	for n, seg := range segs {
		if n == 0 || seg == "" {
			continue
		}
		if n == len(segs)-1 {
			if at := strings.Index(seg, "@"); at >= 0 {
				seg = seg[:at]
			}
			for _, v := range versions {
				if v != "" && strings.HasSuffix(seg, ":"+v) {
					seg = strings.TrimSuffix(seg, ":"+v)
					break
				}
			}
		}
		for _, v := range versions {
			if v == "" {
				continue
			}
			if seg == v || seg == "v"+v {
				seg = versionPlaceholder
				break
			}
			if strings.HasSuffix(seg, "-"+v) {
				seg = strings.TrimSuffix(seg, v) + versionPlaceholder
				break
			}
		}
		segs[n] = seg
	}
	return head + strings.Join(segs, "/")
}

func cleanChartURL(raw string, dropArchiveName bool) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" && u.Scheme == "" {
		return strings.TrimRight(raw, "/")
	}
	u.User, u.RawQuery, u.Fragment, u.RawFragment = nil, "", "", ""
	u.Host = strings.ToLower(u.Host)
	p := strings.TrimRight(u.Path, "/")
	if dropArchiveName && strings.HasSuffix(p, ".tgz") {
		p = path.Dir(p)
	}
	u.Path, u.RawPath = p, ""
	return u.String()
}

// describeChartSource is a chart source as the message prints it: url (without credentials) and repo,
// capped.
func describeChartSource(c *compositiondefinitionsv1alpha1.ChartInfo) string {
	if c == nil {
		return "no chart"
	}
	s := cleanChartURL(c.Url, false)
	if c.Repo != "" {
		s += " (repo " + c.Repo + ")"
	}
	return truncateUTF8(s, maxSourceInMessage)
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// stampChartDigests puts the content and source digests on info, the status.chart this pass records. A
// chart whose files cannot be read leaves them empty: the record then says "not comparable", never a
// stale value. It never fails the pass.
func stampChartDigests(info *compositiondefinitionsv1alpha1.ChartStatus, fsys fs.FS, dir string, spec *compositiondefinitionsv1alpha1.ChartInfo, log logging.Logger) {
	d, err := chart.ContentDigest(fsys, dir)
	if err != nil {
		log.Debug("hashing the chart's files for status.chart.contentDigest", "error", err)
		return
	}
	info.ContentDigest, info.SourceDigest = d, chartSourceDigest(spec)
}

// clearChartDigests drops the digests of a record whose chart this pass could read but not describe.
func clearChartDigests(cr *compositiondefinitionsv1alpha1.CompositionDefinition) {
	if cr.Status.Chart != nil {
		cr.Status.Chart.ContentDigest, cr.Status.Chart.SourceDigest = "", ""
	}
}

// chartDigestsOf is the pair a sibling's wake-up is decided on: a change of either wakes the other
// definitions of the Kind. The writer of both is the definition's own Observe, from its own spec and its
// own fetch: they never depend on a sibling, so a reconcile cannot cause one.
func chartDigestsOf(cd *compositiondefinitionsv1alpha1.CompositionDefinition) [2]string {
	if cd.Status.Chart == nil {
		return [2]string{}
	}
	return [2]string{cd.Status.Chart.ContentDigest, cd.Status.Chart.SourceDigest}
}

type kindVerdict int

const (
	verdictSame kindVerdict = iota + 1
	verdictSourcesDiffer
	verdictNotComparable
	verdictDifferent
)

// rank orders the verdicts: a proven difference, then "cannot tell" (either kind), then same.
func (v kindVerdict) rank() int {
	switch v {
	case verdictDifferent:
		return 3
	case verdictSourcesDiffer, verdictNotComparable:
		return 2
	}
	return 1
}

type kindComparison struct {
	verdict kindVerdict
	other   *compositiondefinitionsv1alpha1.CompositionDefinition
	// why is the verdict's own sentence, after the other definition's name.
	why string
}

// compareWithOlder judges self (whose own status.chart this pass just recorded) against one older definition
// of the same Kind, from the two records alone.
func compareWithOlder(self, other *compositiondefinitionsv1alpha1.CompositionDefinition, kind string) kindComparison {
	name := other.Namespace + "/" + other.Name
	// sources is the parenthesis that names where the two charts come from. The other definition's source
	// is printed only when it lives in this definition's namespace: someone who may read only their own
	// namespace must not learn a private registry address from a definition of another one.
	sources := func() string {
		if other.Namespace != self.Namespace {
			return "(this definition: " + describeChartSource(self.Spec.Chart) + "; the other's source is in its own spec.chart)"
		}
		return "(" + describeChartSource(self.Spec.Chart) + " / " + describeChartSource(other.Spec.Chart) + ")"
	}
	notComparable := func(why string) kindComparison {
		return kindComparison{verdictNotComparable, other, fmt.Sprintf("cannot tell whether %s defines Kind %s from the same chart: %s", name, kind, why)}
	}
	sc, oc := self.Status.Chart, other.Status.Chart
	if sc == nil || sc.ContentDigest == "" || sc.SourceDigest == "" {
		return notComparable("this definition's chart files could not be hashed on this pass")
	}
	if oc == nil || oc.ContentDigest == "" || oc.SourceDigest == "" {
		return notComparable(name + " has not recorded its chart (it has not been read by this core-provider version, or its files could not be hashed)")
	}
	if other.Spec.Chart == nil || chartSourceDigest(other.Spec.Chart) != oc.SourceDigest {
		return notComparable(name + " has changed its chart since it recorded it and has not read it again")
	}
	if sc.Version == oc.Version {
		if sc.ContentDigest == oc.ContentDigest {
			return kindComparison{verdictSame, other, fmt.Sprintf("%s also defines Kind %s %s from the same chart files", name, kind, sc.Version)}
		}
		return kindComparison{verdictDifferent, other, fmt.Sprintf(
			"%s also defines Kind %s %s, from a different chart: both share one CRD version, so the API server checks the compositions of both against one schema, which may not be this chart's; the chart files differ %s",
			name, kind, sc.Version, sources())}
	}
	if chartSourceKey(self.Spec.Chart, ownVersions(self)...) == chartSourceKey(other.Spec.Chart, ownVersions(other)...) {
		return kindComparison{verdictSame, other, fmt.Sprintf("%s also defines Kind %s, at chart version %s, from the same source", name, kind, oc.Version)}
	}
	return kindComparison{verdictSourcesDiffer, other, fmt.Sprintf(
		"%s also defines Kind %s, at chart version %s, from a different source %s: both feed one CRD and may be different charts that share a name; charts of different versions cannot be compared",
		name, kind, oc.Version, sources())}
}

// kindFromOneChartCondition is self's KindFromOneChart. cds are the definitions whose status says they
// serve self's Group+Kind (self may be among them). Only the older ones that are not being deleted count,
// oldest first: the worst verdict wins, the oldest definition at the worst rank is the one named, and the
// others are counted. The message is a function of the inputs alone (no time, no map order), so an
// unchanged situation writes nothing.
func kindFromOneChartCondition(self *compositiondefinitionsv1alpha1.CompositionDefinition, kind string, cds []compositiondefinitionsv1alpha1.CompositionDefinition) rtv1.Condition {
	var older []*compositiondefinitionsv1alpha1.CompositionDefinition
	for i := range cds {
		cd := &cds[i]
		if cd.Name == self.Name && cd.Namespace == self.Namespace {
			continue
		}
		if cd.GetDeletionTimestamp() != nil || !olderDefinition(cd, self) {
			continue
		}
		older = append(older, cd)
	}
	if len(older) == 0 {
		return cdreason.KindNoEarlierDefinition.WithMessage(truncateUTF8(fmt.Sprintf("no older CompositionDefinition produces Kind %s", kind), maxKindFromOneChartMessage))
	}
	sort.SliceStable(older, func(i, j int) bool { return olderDefinition(older[i], older[j]) })
	var worst kindComparison
	for _, o := range older {
		c := compareWithOlder(self, o, kind)
		if worst.other == nil || c.verdict.rank() > worst.verdict.rank() {
			worst = c
		}
	}
	msg := worst.why
	if n := len(older) - 1; n > 0 {
		msg += fmt.Sprintf("; %d other older definition(s) of this Kind are not named", n)
	}
	msg = truncateUTF8(msg, maxKindFromOneChartMessage)
	switch worst.verdict {
	case verdictSame:
		return cdreason.KindSameChart.WithMessage(msg)
	case verdictDifferent:
		return cdreason.KindDifferentChart.WithMessage(msg)
	case verdictSourcesDiffer:
		return cdreason.KindSourcesDiffer.WithMessage(msg)
	}
	return cdreason.KindChartsNotComparable.WithMessage(msg)
}

// observeKindFromOneChart sets cr's KindFromOneChart from the cached definitions that serve chartGK. A list that cannot be read leaves the condition as it was: this condition never fails a
// pass. It writes nothing but the condition.
func (e *external) observeKindFromOneChart(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, kind string, chartGK schema.GroupKind, log logging.Logger) {
	cds, err := getters.GetCompositionDefinitions(ctx, e.mgmt, chartGK)
	if err != nil {
		log.Debug("listing the definitions of the Kind for KindFromOneChart; the condition keeps its value", "error", err)
		return
	}
	cr.SetConditions(kindFromOneChartCondition(cr, kind, cds))
}

// ownVersions are the chart versions a definition names for itself: the one it recorded and the one in
// its spec.
func ownVersions(cd *compositiondefinitionsv1alpha1.CompositionDefinition) []string {
	var v []string
	if cd.Status.Chart != nil {
		v = append(v, cd.Status.Chart.Version)
	}
	if cd.Spec.Chart != nil {
		v = append(v, cd.Spec.Chart.Version)
	}
	return v
}

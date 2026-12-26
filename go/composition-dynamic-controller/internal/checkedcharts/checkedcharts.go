// Package checkedcharts decides whether the sentence a chart's author wrote (`fail`, `required`) is shown:
// only for a chart whose sentences were read and found to be fixed text, a chart on the list of the
// platform's settings. For every other chart the reader learns that the chart refused its values, and in which file and line.
//
// The list opens these sentences and nothing else: not a refusal by values.schema.json, not a parser's
// error, not an error of `tpl`.
//
// The same package is in the chart-inspector and in the composition-dynamic-controller, which are
// separate modules; TestBothCopiesAreEqual holds the copies together.
package checkedcharts

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"text/template"

	"github.com/Masterminds/semver/v3"
	"github.com/krateo-platformops/plumbing/kubeutil/errortext"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// maxEntries bounds the list; a longer one is a mistake in the settings and is refused as a whole.
	maxEntries = 5000
	// maxSentence bounds what is shown of one sentence, in bytes.
	maxSentence = 2000
	// withoutTemplates is an entry's optional last word: the chart runs `tpl` on some value, so its
	// sentences are fixed text only while no value contains template text.
	withoutTemplates = "values-without-templates"
	// helmMarker starts the marks helm puts around a sentence. A value that contains it could make helm
	// take other text for the sentence, so with such a value no sentence is shown.
	helmMarker = "HELM_ERR_"
)

var (
	address = regexp.MustCompile(`^oci://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]+([._-]+[a-z0-9]+)*)+$`)
	limit   = regexp.MustCompile(`^(>=|<=|=|>|<)([0-9][0-9A-Za-z.+-]*)$`)
)

type bound struct {
	op string
	v  *semver.Version
}

type entry struct {
	bounds           []bound
	withoutTemplates bool
}

// List is the parsed list. The zero value and a nil *List allow nothing.
type List struct {
	entries map[string][]entry
	n       int
}

// Len is the number of entries, for the line that is logged at start.
func (l *List) Len() int {
	if l == nil {
		return 0
	}
	return l.n
}

// Parse reads one entry per line: the chart's OCI address without a version, then limits (">=1.2.0
// <=1.4.0", all of which must hold; one of them ends the entry upwards), then optionally "values-without-templates". Several lines
// for one address are alternatives. Empty lines and lines that start with # are skipped.
//
// A line that cannot be read is left out and reported, and the others count: leaving one out only hides
// a sentence. The errors name the line's number, not its text.
func Parse(lines []string) (*List, []error) {
	l := &List{entries: map[string][]entry{}}
	var errs []error
	for i, line := range lines {
		words := strings.Fields(line)
		if len(words) == 0 || strings.HasPrefix(words[0], "#") {
			continue
		}
		e, err := parseEntry(words)
		if err != nil {
			errs = append(errs, fmt.Errorf("line %d: %w", i+1, err))
			continue
		}
		if l.n++; l.n > maxEntries {
			return &List{}, []error{fmt.Errorf("more than %d entries: the whole list is ignored", maxEntries)}
		}
		l.entries[words[0]] = append(l.entries[words[0]], e)
	}
	return l, errs
}

// FromFile reads the list from a mounted settings file, one entry per line. It is read at every use and not
// kept, so a change of the settings counts without a restart. An empty path, or a file that does not
// exist, is a list without entries: the sentences stay hidden.
func FromFile(path string) (*List, []error) {
	if path == "" {
		return &List{}, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &List{}, nil
	}
	if err != nil {
		return &List{}, []error{errors.New("the file with the list of checked charts cannot be read")}
	}
	return Parse(strings.Split(string(b), "\n"))
}

func parseEntry(words []string) (entry, error) {
	var e entry
	upper := false
	if !address.MatchString(words[0]) {
		return e, errors.New("the first word is not the OCI address of one chart, without a version and without wildcards")
	}
	for i, w := range words[1:] {
		if w == withoutTemplates {
			if i != len(words)-2 {
				return e, errors.New(withoutTemplates + " is not the last word")
			}
			e.withoutTemplates = true
			continue
		}
		m := limit.FindStringSubmatch(w)
		if m == nil {
			return e, errors.New("a word is neither a limit such as >=1.2.0 nor " + withoutTemplates)
		}
		v, err := semver.StrictNewVersion(m[2])
		if err != nil {
			return e, errors.New("a limit does not name a full version such as 1.2.0")
		}
		e.bounds = append(e.bounds, bound{op: m[1], v: v})
		upper = upper || m[1][0] != '>'
	}
	if !upper {
		return e, errors.New("no upper limit: end the entry at the last version whose sentences were read, for example <=1.4.0")
	}
	return e, nil
}

// Allows reports whether the author's sentence of this chart may be shown for these values.
//
// url and repo are the definition's spec.chart.url and spec.chart.repo: one chart can be written as the
// whole address in url, or as the path in url and the name in repo. values are ALL values the render saw:
// the chart's own defaults, those of its subcharts, the composition's and the ones Krateo adds. complete
// is false when the caller could not put them together; then an entry that depends on them does not count.
func (l *List) Allows(url, repo, version string, values map[string]any, complete bool) bool {
	if l == nil || len(l.entries) == 0 {
		return false
	}
	v, err := semver.StrictNewVersion(version)
	if err != nil {
		return false
	}
	if contains(values, helmMarker) {
		return false
	}
	for _, e := range l.entries[chartAddress(url, repo)] {
		if e.covers(v) && (!e.withoutTemplates || (complete && !contains(values, "{{"))) {
			return true
		}
	}
	return false
}

// chartAddress joins url and repo the way the chart is fetched.
func chartAddress(url, repo string) string {
	url = strings.TrimSuffix(url, "/")
	if repo == "" || !strings.HasPrefix(url, "oci://") {
		return url
	}
	return url + "/" + repo
}

// covers reports whether v is within the entry's limits. A pre-release, or a version with build metadata,
// counts only when the entry names exactly that version: a range speaks for published versions, and nobody
// has read the sentences of a build in between.
func (e entry) covers(v *semver.Version) bool {
	if v.Prerelease() != "" || v.Metadata() != "" {
		return len(e.bounds) == 1 && e.bounds[0].op == "=" && e.bounds[0].v.Original() == v.Original()
	}
	for _, b := range e.bounds {
		c := v.Compare(b.v)
		ok := false
		switch b.op {
		case ">=":
			ok = c >= 0
		case "<=":
			ok = c <= 0
		case ">":
			ok = c > 0
		case "<":
			ok = c < 0
		case "=":
			ok = c == 0 && b.v.Metadata() == ""
		}
		if !ok {
			return false
		}
	}
	return true
}

// contains reports whether any string in v, a map's keys included, contains s.
func contains(v any, s string) bool {
	switch t := v.(type) {
	case string:
		return strings.Contains(t, s)
	case map[string]any:
		for k, x := range t {
			if strings.Contains(k, s) || contains(x, s) {
				return true
			}
		}
	case map[string]string:
		for k, x := range t {
			if strings.Contains(k, s) || strings.Contains(x, s) {
				return true
			}
		}
	case []any:
		for _, x := range t {
			if contains(x, s) {
				return true
			}
		}
	case []string:
		for _, x := range t {
			if strings.Contains(x, s) {
				return true
			}
		}
	case nil, bool, int, int32, int64, float32, float64:
	default:
		// A type this function does not know may hold the text: say so, which hides the sentence.
		return !isNumber(v)
	}
	return false
}

func isNumber(v any) bool {
	n, ok := v.(interface{ Float64() (float64, error) }) // json.Number
	if !ok {
		return false
	}
	_, err := n.Float64()
	return err == nil
}

// refused is the one form in which helm hands over an author's sentence (engine.cleanupExecError): the
// error's text starts with it and the rest is the sentence.
var refused = regexp.MustCompile(`(?s)^execution error at \(([A-Za-z0-9_./-]{1,250}):([0-9]{1,6})(?::[0-9]{1,6})?\): (.+)$`)

// Sentence returns the author's sentence of err, with the file and line it comes from. ok is false when
// err holds none: then nothing of err's text may be shown.
//
// It looks for the ERROR helm made, not for the words anywhere in a text: a value that repeats the words
// is inside another error's text and is never at the start of one of its own.
func Sentence(err error) (sentence, file, line string, ok bool) {
	for depth := 0; err != nil && depth < 50; depth++ {
		if m := refused.FindStringSubmatch(err.Error()); m != nil {
			return shorten(m[3]), m[1], m[2], true
		}
		switch u := err.(type) {
		case interface{ Unwrap() error }:
			err = u.Unwrap()
		case interface{ Unwrap() []error }:
			for _, x := range u.Unwrap() {
				if s, f, l, ok := Sentence(x); ok {
					return s, f, l, true
				}
			}
			return "", "", "", false
		default:
			return "", "", "", false
		}
	}
	return "", "", "", false
}

func shorten(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxSentence {
		return s
	}
	return strings.ToValidUTF8(s[:maxSentence], "") + " ..."
}

// UnservedLookup returns the kind of a chart's `lookup` that failed because the API server did not know it:
// err is a failure inside a template and holds the NotFound of the discovery. (helm's lookup keeps a NotFound of
// an object to itself.) Only the kind is text, in helm's own words; one that a template built from a value and
// that has not the form of a kind is not returned.
func UnservedLookup(err error) (gvk schema.GroupVersionKind, ok bool) {
	var execErr template.ExecError
	if !errors.As(err, &execErr) || !apierrors.IsNotFound(err) {
		return gvk, false
	}
	m := unservedKind.FindStringSubmatch(execErr.Error())
	if m == nil {
		return gvk, false
	}
	gv, perr := schema.ParseGroupVersion(m[1])
	return gv.WithKind(m[2]), perr == nil
}

var unservedKind = regexp.MustCompile(`unable to get apiresource from unstructured: ([a-z0-9./-]{0,300}), Kind=([A-Z][A-Za-z0-9]{0,62})(?::|$)`)

// SchemaRefused is the text when the values do not satisfy a chart's values.schema.json, for a listed chart
// as well: the list is about the sentences a chart's author wrote.
const SchemaRefused = "the values do not satisfy the chart's values.schema.json; which one is not shown here"

// TemplateRefused is what may be shown when a chart's templates refused the values: the author's sentence for
// a chart on the list, and otherwise only the file and the line. The arguments after err are those of Allows;
// after a failed render the chart's defaults are not at hand, so an entry that depends on them does not count.
func (l *List) TemplateRefused(err error, url, repo, version string, values map[string]any) string {
	sentence, file, line, ok := Sentence(err)
	kind, unserved := UnservedLookup(err)
	switch {
	case !ok && unserved:
		return "The blueprint looks up a kind this cluster does not serve: " + kind.String()
	case !ok:
		return "The blueprint refused these values; " + errortext.PublicText(err, errortext.Object{}, "")
	case l.Allows(url, repo, version, values, false):
		return fmt.Sprintf("The blueprint refused these values: %s (%s:%s)", sentence, file, line)
	}
	return fmt.Sprintf("The blueprint refused these values, in %s:%s; its own text is not shown here", file, line)
}

// HelmLine is a line of helm's own log. Helm puts errors into it as errors, as text inside a longer text
// ("warning: Upgrade %q failed: ...") and as the whole line; the text of each is worded here. What else it
// logs are names, which hold no space, and numbers.
func HelmLine(format string, v ...interface{}) string {
	public := func(err error) string { return errortext.PublicText(err, errortext.Object{}, "helm") }
	if len(v) == 0 && strings.ContainsAny(format, ":\"") {
		return public(errors.New(format))
	}
	args := make([]interface{}, len(v))
	for i := range v {
		args[i] = v[i]
		switch a := v[i].(type) {
		case error:
			args[i] = public(a)
		case []error:
			args[i] = public(errors.Join(a...))
		case string:
			if strings.ContainsAny(a, " \t\n") {
				args[i] = public(errors.New(a))
			}
		}
	}
	return fmt.Sprintf(format, args...)
}

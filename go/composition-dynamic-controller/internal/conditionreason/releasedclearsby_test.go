package conditionreason

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// releasedClearsBy records the route (Reason.Route: the row's clearsBy, and an undetermined row's candidate
// routes) every released reason carried when its release shipped. docs/ready-reasons.registry.json
// publishes it as the schema-v1 `clearsBy` / `_undetermined`, and observability derives alerts from it, so
// a released row's route must not change silently. TestReleasedReasonsAreStillListed keys on
// condition/status/reason/writer and Since, and TestReleasedClassesAreUnchanged on the class: neither sees
// a route change. This file is what the route is checked against.
//
// The mechanism, names and file shape are those of the class guard (internal/composition/releasedclasses_test.go).
const releasedClearsBy = "testdata/released-clearsby.txt"

const releasedClearsByHeader = `# The route (clearsBy) of every released reason, one per line: condition/status/reason/writer, a tab, and
# the route the reason had in its last release: its clearsBy, an undetermined row's candidate routes after
# a colon (sorted, joined by +), or "none" on a row that has no clearsBy. Read by TestReleasedRoutesAreUnchanged.
# A released row whose route in Table differs from the one recorded here fails the test unless the row's
# Doc names the change: Rerouted{In: <release or Unreleased>, From: <the recorded route>}. That makes a
# reroute visible in the diff of the change that does it, and deliberate. The release that ships it
# rewrites the route here (TestReasonTablesAreReleaseReady with UPDATE_READY_REASONS=1, docs/release.md)
# and appends the routes of the newly released reasons.
`

func readRoutesFile(t *testing.T, path string) (map[string]string, []string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && os.Getenv("UPDATE_READY_REASONS") == "1" {
			return map[string]string{}, nil
		}
		t.Fatalf("%v (run with UPDATE_READY_REASONS=1 to create it)", err)
	}
	routes := map[string]string{}
	var order []string
	for i, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "\t")
		if !ok || v == "" {
			t.Fatalf("%s:%d: want <key>\\t<route>, got %q", path, i+1, line)
		}
		if _, dup := routes[k]; dup {
			t.Fatalf("%s:%d: %s listed twice", path, i+1, k)
		}
		routes[k] = v
		order = append(order, k)
	}
	return routes, order
}

// writeRoutesFile writes routes in the order given, then the keys in added, sorted.
func writeRoutesFile(t *testing.T, path string, routes map[string]string, order, added []string) {
	t.Helper()
	var b strings.Builder
	b.WriteString(releasedClearsByHeader)
	for _, k := range order {
		fmt.Fprintf(&b, "%s\t%s\n", k, routes[k])
	}
	sort.Strings(added)
	for _, k := range added {
		fmt.Fprintf(&b, "%s\t%s\n", k, routes[k])
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// recordReleasedRoutes is the release step for the routes: a row in rows with no route recorded gets its
// current one, and a row whose Rerouted.In shipping reports true has the recorded one replaced by it.
// inRelease says which rows are released reasons (the test: released-reasons.txt; the release gate: all).
func recordReleasedRoutes(t *testing.T, rows map[string]Reason, inRelease func(string) bool, shipping func(string) bool) map[string]string {
	t.Helper()
	routes, order := readRoutesFile(t, releasedClearsBy)
	var added []string
	for k, r := range rows {
		if !inRelease(k) {
			continue
		}
		if _, ok := routes[k]; !ok {
			routes[k] = r.Route()
			added = append(added, k)
		} else if rr := r.Rerouted(); rr != nil && shipping(rr.In) {
			routes[k] = r.Route()
		}
	}
	writeRoutesFile(t, releasedClearsBy, routes, order, added)
	return routes
}

// checkReleasedRoutes returns one message per released row in rows whose route differs from the recorded
// one without a Rerouted naming it, and per row recorded here that is not a released reason. Separate
// from the test so the control can feed it a rerouted row.
func checkReleasedRoutes(recorded map[string]string, rows map[string]Reason, released map[string]string) []string {
	var problems []string
	for k := range released {
		r, listed := rows[k]
		if !listed {
			continue // a removal is TestReleasedReasonsAreStillListed's to report
		}
		was, ok := recorded[k]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: released in %s and has no route recorded in %s", k, released[k], releasedClearsBy))
			continue
		}
		now, rr := r.Route(), r.Rerouted()
		switch {
		case now == was && rr == nil:
		case now == was && rr != nil && releaseTag.MatchString(rr.In):
			// shipped: the recorded route is the new one, and the row keeps the history of the change
		case now == was && rr != nil:
			problems = append(problems, fmt.Sprintf("%s: Rerouted{In: %s, From: %s} but the route is still %s: drop it, or change the route", k, rr.In, rr.From, was))
		case rr == nil:
			problems = append(problems, fmt.Sprintf("%s: the route is %q and %s records %q for a released row: a released reason's route changes only with Rerouted{In, From} on its Doc, so the change is visible and deliberate (set Rerouted{In: Unreleased, From: %q})", k, now, releasedClearsBy, was, was))
		case rr.From != was:
			problems = append(problems, fmt.Sprintf("%s: Rerouted.From is %q and %s records %q", k, rr.From, releasedClearsBy, was))
		case rr.In != Unreleased && !releaseTag.MatchString(rr.In):
			problems = append(problems, fmt.Sprintf("%s: Rerouted.In %q is neither a release tag nor %q", k, rr.In, Unreleased))
		}
	}
	for k := range recorded {
		if _, ok := released[k]; !ok {
			problems = append(problems, fmt.Sprintf("%s: a route is recorded in %s for a reason %s does not list as released", k, releasedClearsBy, releasedReasons))
		}
	}
	sort.Strings(problems)
	return problems
}

func tableRows() map[string]Reason {
	rows := map[string]Reason{}
	for _, r := range Table() {
		rows[reasonKey(string(r.Type()), string(r.Status()), r.String(), string(r.Writer()))] = r
	}
	return rows
}

// TestReleasedRoutesAreUnchanged: the route of a released reason is what testdata/released-clearsby.txt
// records, or the row says in its Doc that it was rerouted. CONTROL: a row whose clearsBy, or whose
// undetermined candidate routes, are changed without Rerouted is reported, one with a matching Rerouted
// is not, and one naming the wrong From is, so the check cannot pass over an empty or inert comparison.
//
// With UPDATE_READY_REASONS=1 it records the route of every released reason that has none, and the new
// route of a released row whose Rerouted.In is a release tag.
func TestReleasedRoutesAreUnchanged(t *testing.T) {
	released, _ := readReleased(t)
	rows := tableRows()
	if os.Getenv("UPDATE_READY_REASONS") == "1" {
		recordReleasedRoutes(t, rows, func(k string) bool { _, ok := released[k]; return ok }, releaseTag.MatchString)
	}
	recorded, _ := readRoutesFile(t, releasedClearsBy)
	t.Logf("%d routes recorded for %d released reasons", len(recorded), len(released))
	if len(recorded) < 52 {
		t.Fatalf("control: only %d routes read from %s", len(recorded), releasedClearsBy)
	}
	for _, p := range checkReleasedRoutes(recorded, rows, released) {
		t.Error(p)
	}

	// CONTROL: a released row with a plain clearsBy and one with an undetermined one, each presented changed.
	var plain, undet string
	for k := range released {
		switch route := recorded[k]; {
		case route == "controller" && (plain == "" || k < plain):
			plain = k
		case strings.HasPrefix(route, "undetermined:") && (undet == "" || k < undet):
			undet = k
		}
	}
	if plain == "" || undet == "" {
		t.Fatalf("control: no released row with a plain route (%q) or an undetermined one (%q)", plain, undet)
	}
	mutate := func(key string, change func(*Doc), rr *Rerouted) map[string]Reason {
		cp := rows[key]
		d := cp.docOf()
		change(&d)
		d.Rerouted = rr
		cp.doc = &d
		out := map[string]Reason{}
		for k, v := range rows {
			out[k] = v
		}
		out[key] = cp
		return out
	}
	toOutside := func(d *Doc) { d.ClearsBy = ClearsByOutside }
	otherRoutes := func(d *Doc) {
		d.Undetermined = &Undetermined{Routes: []ClearsBy{ClearsByController, ClearsByDeliberate}, Why: d.Undetermined.Why}
	}
	for _, c := range []struct {
		name   string
		key    string
		change func(*Doc)
	}{{"clearsBy", plain, toOutside}, {"undetermined routes", undet, otherRoutes}} {
		was := recorded[c.key]
		if got := checkReleasedRoutes(recorded, mutate(c.key, c.change, nil), released); len(got) != 1 || !strings.Contains(got[0], "Rerouted{In, From}") || !strings.Contains(got[0], was) {
			t.Errorf("control: a released row's %s changed without Rerouted is not reported once, naming the recorded route %q: %v", c.name, was, got)
		}
		if got := checkReleasedRoutes(recorded, mutate(c.key, c.change, &Rerouted{In: Unreleased, From: was}), released); len(got) != 0 {
			t.Errorf("control: a rerouted row (%s) naming its recorded route is refused: %v", c.name, got)
		}
		if got := checkReleasedRoutes(recorded, mutate(c.key, c.change, &Rerouted{In: Unreleased, From: "spec"}), released); len(got) != 1 {
			t.Errorf("control: a Rerouted (%s) naming the wrong From is not reported once: %v", c.name, got)
		}
	}
}

// TestReleasedRoutesRoundTrip: what the release step writes is what the guard reads back, in order.
func TestReleasedRoutesRoundTrip(t *testing.T) {
	rows := tableRows()
	routes := map[string]string{}
	var keys []string
	for k, r := range rows {
		routes[k] = r.Route()
		keys = append(keys, k)
	}
	sort.Strings(keys)
	path := filepath.Join(t.TempDir(), "released-clearsby.txt")
	writeRoutesFile(t, path, routes, nil, keys)
	got, order := readRoutesFile(t, path)
	if !reflect.DeepEqual(got, routes) || !reflect.DeepEqual(order, keys) || len(got) == 0 {
		t.Fatalf("round trip lost rows: wrote %d, read %d", len(routes), len(got))
	}
}

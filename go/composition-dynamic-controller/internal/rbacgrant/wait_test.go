package rbacgrant

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func fixedInputs() Inputs {
	return Inputs{
		CompositionUID: "6f1c2a9e-0d3b-4c7a-9a55-2b8f1e4d7c10", CompositionGeneration: 3, ReleaseName: "portal-xk2ab",
		DefinitionUID: "a1b2c3d4-0000-4000-8000-000000000001", DefinitionGeneration: 7,
		ChartURL: "oci://ghcr.io/krateo/charts/portal", ChartVersion: "1.8.70",
	}
}

// inputsFromBlock reads one ```digest-vector block of the contract page: the eight name=value lines and the
// expected sha256, parsed independently of Digest.
func inputsFromBlock(t *testing.T, block string) (Inputs, string) {
	t.Helper()
	kv := map[string]string{}
	var order []string
	for _, line := range strings.Split(strings.TrimSpace(block), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("a line of a digest-vector block has no '=': %q", line)
		}
		if k != "sha256" {
			order = append(order, k)
		}
		kv[k] = v
	}
	if strings.Join(order, ",") != strings.Join(FieldNames(), ",") {
		t.Fatalf("the block lists %v, want %v in this order", order, FieldNames())
	}
	gen := func(k string) int64 {
		n, err := strconv.ParseInt(kv[k], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	return Inputs{
		CompositionUID: kv["compositionUID"], CompositionGeneration: gen("compositionGeneration"), ReleaseName: kv["releaseName"],
		DefinitionUID: kv["definitionUID"], DefinitionGeneration: gen("definitionGeneration"),
		ChartURL: kv["chartURL"], ChartVersion: kv["chartVersion"], ChartDigest: kv["chartDigest"],
	}, kv["sha256"]
}

// TestDigestMatchesTheDocumentsVectors computes every golden vector on the contract page, which the granter's
// module computes too: the one place where the two digests are held to each other.
func TestDigestMatchesTheDocumentsVectors(t *testing.T) {
	doc, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```digest-vector\\n(.*?)```").FindAllStringSubmatch(string(doc), -1)
	if len(blocks) < 2 {
		t.Fatalf("%d digest-vector blocks on the page, want at least the two the contract defines", len(blocks))
	}
	withDigest := false
	for i, b := range blocks {
		in, want := inputsFromBlock(t, b[1])
		if !ValidDigest(want) {
			t.Fatalf("block %d: %q is not a digest", i, want)
		}
		if got := Digest(in); got != want {
			t.Errorf("block %d: Digest = %s, the page says %s", i, got, want)
		}
		withDigest = withDigest || in.ChartDigest != ""
	}
	if !withDigest {
		t.Error("no block sets chartDigest: the optional input is untested")
	}
	// Control: the check can fail.
	in, want := inputsFromBlock(t, blocks[0][1])
	in.CompositionGeneration++
	if Digest(in) == want {
		t.Error("control: a changed input did not change the digest")
	}
}

// Each input, changed alone, moves the digest, and no value spills into its neighbour.
func TestDigestEachInputMatters(t *testing.T) {
	base := Digest(fixedInputs())
	changes := map[string]func(*Inputs){
		"compositionUID":        func(i *Inputs) { i.CompositionUID += "x" },
		"compositionGeneration": func(i *Inputs) { i.CompositionGeneration++ },
		"releaseName":           func(i *Inputs) { i.ReleaseName += "x" },
		"definitionUID":         func(i *Inputs) { i.DefinitionUID += "x" },
		"definitionGeneration":  func(i *Inputs) { i.DefinitionGeneration++ },
		"chartURL":              func(i *Inputs) { i.ChartURL += "x" },
		"chartVersion":          func(i *Inputs) { i.ChartVersion += "x" },
		"chartDigest":           func(i *Inputs) { i.ChartDigest = "sha256:" + strings.Repeat("a", 64) },
	}
	names := FieldNames()
	if len(names) != len(changes) {
		t.Fatalf("%d fields, %d cases", len(names), len(changes))
	}
	for _, n := range names {
		c, ok := changes[n]
		if !ok {
			t.Errorf("no case for %s", n)
			continue
		}
		in := fixedInputs()
		c(&in)
		if Digest(in) == base {
			t.Errorf("changing %s does not move the digest", n)
		}
	}
}

func marker(state, digest string) Marker {
	return Marker{Found: true, State: state, Digest: digest, Message: "why"}
}

func heartbeat(age time.Duration) Heartbeat {
	return Heartbeat{Found: true, RenewTime: t0.Add(-age), Duration: 30 * time.Second}
}

func TestHeartbeatFresh(t *testing.T) {
	for _, tc := range []struct {
		name string
		hb   Heartbeat
		want bool
	}{
		{"just renewed", heartbeat(0), true},
		{"at its own duration", heartbeat(30 * time.Second), true},
		{"past its own duration", heartbeat(30*time.Second + time.Millisecond), false},
		{"no Lease", Heartbeat{}, false},
		{"never renewed", Heartbeat{Found: true}, false},
		{"no duration: the default", Heartbeat{Found: true, RenewTime: t0.Add(-DefaultHeartbeatFreshness)}, true},
		{"no duration, past the default", Heartbeat{Found: true, RenewTime: t0.Add(-DefaultHeartbeatFreshness - time.Second)}, false},
	} {
		if got := tc.hb.Fresh(t0); got != tc.want {
			t.Errorf("%s: Fresh = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDecide(t *testing.T) {
	want := Digest(fixedInputs())
	other := strings.Repeat("ab", 32)
	fresh, stale := heartbeat(time.Second), heartbeat(time.Hour)
	for _, tc := range []struct {
		name  string
		m     Marker
		hb    Heartbeat
		since time.Time
		want  Outcome
	}{
		{"granted, matching", marker(GrantStateGranted, want), fresh, time.Time{}, Proceed},
		{"granted, matching, heartbeat stale: grants in place keep working", marker(GrantStateGranted, want), stale, time.Time{}, Proceed},
		{"granted, matching, pending for an hour", marker(GrantStateGranted, want), fresh, t0.Add(-time.Hour), Proceed},
		{"granted, stale digest, heartbeat fresh", marker(GrantStateGranted, other), fresh, time.Time{}, Pending},
		{"granted, stale digest, heartbeat stale", marker(GrantStateGranted, other), stale, time.Time{}, Unavailable},
		{"granted, no digest at all", marker(GrantStateGranted, ""), fresh, time.Time{}, Pending},
		{"no marker, fresh", Marker{}, fresh, time.Time{}, Pending},
		{"no marker, stale", Marker{}, stale, time.Time{}, Unavailable},
		{"no marker, no Lease", Marker{}, Heartbeat{}, time.Time{}, Unavailable},
		{"refused, matching", marker(GrantStateRefused, want), stale, time.Time{}, Refused},
		{"refused, no digest: a verdict without inputs is read as for these", marker(GrantStateRefused, ""), fresh, time.Time{}, Refused},
		{"refused, other digest: stale", marker(GrantStateRefused, other), fresh, time.Time{}, Pending},
		{"an unknown state", marker("Maybe", want), fresh, time.Time{}, Pending},
		{"pending 1m59s", Marker{}, fresh, t0.Add(-PendingWindow + time.Second), Pending},
		{"pending exactly 2m", Marker{}, fresh, t0.Add(-PendingWindow), Pending},
		{"pending 2m01s", Marker{}, fresh, t0.Add(-PendingWindow - time.Second), Unavailable},
	} {
		d := Decide(tc.m, tc.hb, want, t0, tc.since)
		if d.Outcome != tc.want {
			t.Errorf("%s: %s, want %s (%s)", tc.name, d.Outcome, tc.want, d.Message)
		}
		if d.Message == "" {
			t.Errorf("%s: no message", tc.name)
		}
	}
	// The refusal carries the marker's message, and says so when it has none.
	if d := Decide(marker(GrantStateRefused, want), fresh, want, t0, time.Time{}); d.Message != "why" {
		t.Errorf("the refusal's message is %q, want the marker's", d.Message)
	}
	if d := Decide(Marker{Found: true, State: GrantStateRefused, Digest: want}, fresh, want, t0, time.Time{}); !strings.Contains(d.Message, "no reason") {
		t.Errorf("a refusal with no message reads %q", d.Message)
	}
	// An invalid expected digest can never be granted.
	if d := Decide(marker(GrantStateGranted, "x"), fresh, "x", t0, time.Time{}); d.Outcome == Proceed {
		t.Error("a grant matched an invalid digest")
	}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]string{"": ModeSelf, "self": ModeSelf, "wait": ModeWait, "Wait": ModeSelf, "true": ModeSelf, " wait": ModeSelf} {
		if got := ParseMode(in); got != want {
			t.Errorf("ParseMode(%q) = %s, want %s", in, got, want)
		}
	}
}

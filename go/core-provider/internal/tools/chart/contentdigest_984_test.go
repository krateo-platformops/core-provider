package chart

import (
	"testing"
	"testing/fstest"
)

func files(m map[string]string) fstest.MapFS {
	out := fstest.MapFS{}
	for k, v := range m {
		out[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return out
}

// The digest is of the files under the chart's root, whatever the root directory is called: the same
// chart under two root names (a re-packaged archive) gives one value.
func TestContentDigest_IgnoresTheRootNameAndFileOrder(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := files(map[string]string{"foo/Chart.yaml": "name: foo\n", "foo/values.yaml": "a: 1\n", "foo/templates/x.yaml": "x"})
	b := files(map[string]string{"bar/templates/x.yaml": "x", "bar/values.yaml": "a: 1\n", "bar/Chart.yaml": "name: foo\n"})
	da, err := ContentDigest(a, "foo")
	if err != nil {
		t.Fatal(err)
	}
	db, err := ContentDigest(b, "bar")
	if err != nil {
		t.Fatal(err)
	}
	if da != db {
		t.Errorf("same files under another root: %s != %s", da, db)
	}
}

// One changed byte in any file, a renamed file, or a moved piece of content changes the digest.
func TestContentDigest_ChangesWithAnyFile(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	base := map[string]string{"c/Chart.yaml": "name: foo\n", "c/values.schema.json": "{}", "c/templates/x.yaml": "x"}
	want, _ := ContentDigest(files(base), "c")
	for name, mut := range map[string]func(map[string]string){
		"a template byte": func(m map[string]string) { m["c/templates/x.yaml"] = "y" },
		"the schema":      func(m map[string]string) { m["c/values.schema.json"] = `{"type":"object"}` },
		"an extra file":   func(m map[string]string) { m["c/README.md"] = "" },
		"a renamed file": func(m map[string]string) {
			m["c/templates/z.yaml"] = m["c/templates/x.yaml"]
			delete(m, "c/templates/x.yaml")
		},
	} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		mut(m)
		got, err := ContentDigest(files(m), "c")
		if err != nil {
			t.Fatal(err)
		}
		if got == want {
			t.Errorf("%s did not change the digest", name)
		}
	}
}

// The framing is unambiguous: two different file sets never write the same stream.
func TestContentDigest_FramingIsUnambiguous(t *testing.T) {
	a, _ := ContentDigest(files(map[string]string{"c/a": "b"}), "c")
	b, _ := ContentDigest(files(map[string]string{"c/a": "", "c/b": ""}), "c")
	if a == b {
		t.Error("different file sets share a digest")
	}
}

func TestContentDigest_FormatAndError(t *testing.T) {
	d, err := ContentDigest(files(map[string]string{"c/a": "1"}), "c")
	if err != nil || len(d) != len("sha256:")+64 {
		t.Fatalf("digest %q err %v", d, err)
	}
	if d, err := ContentDigest(files(map[string]string{}), "missing"); err == nil || d != "" {
		t.Errorf("a missing root must be an error and return no digest, got %q %v", d, err)
	}
}

package ownerref

import "testing"

func TestPreferred(t *testing.T) {
	for _, c := range []struct {
		versions []string
		want     string
	}{
		{nil, ""},
		{[]string{"v0-1-1", "v0-1-0", "v0-2-0"}, "v0-1-0"},
		{[]string{"v0-9-0", "v0-10-0"}, "v0-10-0"},
		{[]string{"v0-1-0", "v1beta1", "v1"}, "v1"},
	} {
		if got := Preferred(c.versions); got != c.want {
			t.Errorf("Preferred(%v) = %q, want %q", c.versions, got, c.want)
		}
	}
}

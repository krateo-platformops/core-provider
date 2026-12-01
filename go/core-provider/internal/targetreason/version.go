package targetreason

import (
	"regexp"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/version"
)

var gitVersionRE = regexp.MustCompile(`^v?(\d+)\.(\d+)(?:[.+-]|$)`)

// TooOld reports whether the server is known to run a version below MinMajor.MinMinor. It is true
// only when a version was PARSED and is below the floor. An unparseable version is NOT too old: the
// controller then reports Available, because a distribution's odd version string must not turn a
// working target into a refused one. GitVersion is read first ("v1.36.4-gke.2377000",
// "v1.35.2+k3s1"); the Major/Minor fields are the fallback, and some providers put a "+" on Minor
// ("36+").
func TooOld(info version.Info) bool {
	major, minor, ok := parse(info)
	if !ok {
		return false
	}
	return major < MinMajor || (major == MinMajor && minor < MinMinor)
}

func parse(info version.Info) (major, minor int, ok bool) {
	if m := gitVersionRE.FindStringSubmatch(strings.TrimSpace(info.GitVersion)); m != nil {
		major, _ = strconv.Atoi(m[1])
		minor, _ = strconv.Atoi(m[2])
		return major, minor, true
	}
	mj, err1 := strconv.Atoi(strings.TrimSpace(info.Major))
	mn, err2 := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(info.Minor), "+"))
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return mj, mn, true
}

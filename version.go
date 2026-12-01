package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
)

// version.json holds chit's version, which the hub, the web app and the Nix
// package read too. Bump it with every release (major.minor.patch), and bump
// protocol when hosts and the hub change what they send each other in a way
// that older ones can't follow.
//
//go:embed version.json
var versionJSON []byte

// version is this release of chit, and protocol the version of the protocol
// between hosts and the hub.
var version, protocol = func() (string, int) {
	var v struct {
		Version  string
		Protocol int
	}
	if err := json.Unmarshal(versionJSON, &v); err != nil || v.Version == "" || v.Protocol < 1 {
		panic("version.json is broken")
	}
	return v.Version, v.Protocol
}()

// commit is the git commit chit was built from. The flake sets it; otherwise
// it comes from what go build recorded, if anything.
var commit = ""

func buildCommit() string {
	if commit != "" {
		return commit
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev string
	dirty := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if rev != "" && dirty {
		rev += "-dirty"
	}
	return rev
}

// versionString is the version and, if known, the commit, for people.
func versionString() string {
	if c := buildCommit(); c != "" {
		return version + " (" + c + ")"
	}
	return version
}

// compareVersions compares two major.minor.patch versions, either possibly
// with a pre-release suffix (2.0.0-dev), which comes before the plain version.
// The web app has the same function.
func compareVersions(a, b string) int {
	parse := func(v string) ([3]int, string) {
		v, _, _ = strings.Cut(v, "+")
		main, pre, _ := strings.Cut(v, "-")
		var nums [3]int
		for i, n := range strings.SplitN(main, ".", 3) {
			nums[i], _ = strconv.Atoi(n)
		}
		return nums, pre
	}
	x, xpre := parse(a)
	y, ypre := parse(b)
	for i := range x {
		if x[i] != y[i] {
			if x[i] < y[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case xpre == ypre:
		return 0
	case xpre == "":
		return 1
	case ypre == "":
		return -1
	}
	return strings.Compare(xpre, ypre)
}

// versionNotice says what a host should log about the hub's release, if
// anything: that it needs an update, or that one is available.
func versionNotice(hubVersion string, hubProtocol int) string {
	switch {
	case hubVersion == "":
		return "" // a hub from before versions
	case hubProtocol != protocol:
		return fmt.Sprintf("the hub runs chit %s, which speaks protocol %d, and this is chit %s, which speaks %d: update chit", hubVersion, hubProtocol, version, protocol)
	case compareVersions(version, hubVersion) < 0:
		return fmt.Sprintf("chit %s is available (this is %s); to update, restart chit host with: nix run --refresh github:adamtopaz/chit -- host", hubVersion, version)
	}
	return ""
}

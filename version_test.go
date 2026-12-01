package main

import (
	"regexp"
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`).MatchString(version) {
		t.Errorf("version %q isn't major.minor.patch", version)
	}
	if protocol < 1 {
		t.Errorf("protocol = %d", protocol)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"2.0.0-dev", "2.0.0", -1},
		{"2.0.0", "2.0.0", 0},
		{"2.0.1", "2.0.0", 1},
		{"2.1.0", "2.0.9", 1},
		{"10.0.0", "9.9.9", 1},
		{"2.0.0", "2.0.0-dev", 1},
		{"2.0.0-alpha", "2.0.0-beta", -1},
		{"2.0.0+abc", "2.0.0", 0},
	} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestVersionNotice(t *testing.T) {
	if n := versionNotice(version, protocol); n != "" {
		t.Errorf("same release: %q", n)
	}
	if n := versionNotice("", 0); n != "" {
		t.Errorf("old hub: %q", n)
	}
	if n := versionNotice("999.0.0", protocol); !strings.Contains(n, "999.0.0 is available") {
		t.Errorf("newer hub: %q", n)
	}
	if n := versionNotice("0.0.1", protocol); n != "" {
		t.Errorf("older hub: %q", n)
	}
	if n := versionNotice(version, protocol+1); !strings.Contains(n, "update chit") {
		t.Errorf("other protocol: %q", n)
	}
}

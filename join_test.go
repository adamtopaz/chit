package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestJoinCode(t *testing.T) {
	want := hostConfig{Hub: "https://chit.example.com", Token: "chit_host_abc", AccessID: "id.access", AccessSecret: "s3cret"}
	b, _ := json.Marshal(want)
	code := "chit_join_" + base64.RawURLEncoding.EncodeToString(b)
	got, err := parseJoinCode("  " + code + "\n")
	if err != nil || got.Hub != want.Hub || got.Token != want.Token || got.AccessID != want.AccessID || got.AccessSecret != want.AccessSecret {
		t.Fatalf("parseJoinCode = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "chit_join_", "chit_join_!!!", "chit_host_abc", "chit_join_" + base64.RawURLEncoding.EncodeToString([]byte(`{"hub":"x","token":"nope"}`))} {
		if _, err := parseJoinCode(bad); err == nil {
			t.Errorf("parseJoinCode(%q) succeeded", bad)
		}
	}

	path := filepath.Join(t.TempDir(), "chit", "host.json")
	if err := saveHostConfig(path, got, []string{"relative/dir"}); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	saved, _ := loadHostConfig(path)
	if fi.Mode().Perm() != 0o600 || saved.Token != want.Token || len(saved.Roots) != 1 || !filepath.IsAbs(saved.Roots[0]) {
		t.Errorf("saved config: mode %v, %+v", fi.Mode().Perm(), saved)
	}
}

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func joinCode(c hostConfig) string {
	b, _ := json.Marshal(c)
	return "chit_join_" + base64.RawURLEncoding.EncodeToString(b)
}

// stdinWith returns a file whose contents are s, standing in for a
// non-terminal standard input.
func stdinWith(t *testing.T, s string) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	os.WriteFile(path, []byte(s), 0o600)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestJoinCode(t *testing.T) {
	want := hostConfig{Hub: "https://chit.example.com", Token: "chit_host_abc", AccessID: "id.access", AccessSecret: "s3cret"}
	got, err := parseJoinCode("  " + joinCode(want) + "\n")
	if err != nil || got.Hub != want.Hub || got.Token != want.Token || got.AccessID != want.AccessID || got.AccessSecret != want.AccessSecret {
		t.Fatalf("parseJoinCode = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "chit_join_", "chit_join_!!!", "chit_host_abc", joinCode(hostConfig{Hub: "x", Token: "nope"})} {
		if _, err := parseJoinCode(bad); err == nil {
			t.Errorf("parseJoinCode(%q) succeeded", bad)
		}
	}
}

func TestSecretArguments(t *testing.T) {
	for _, args := range [][]string{
		{"join", "chit_join_abc"},
		{"host", "chit_join_abc"},
		{"host", "init", "--token", "chit_host_abc"},
		{"host", "--config=chit_host_x"},
	} {
		if err := run(args); !errors.Is(err, errSecretArg) {
			t.Errorf("run(%q) = %v, want the secret-argument error", args, err)
		}
	}
	for _, args := range [][]string{{"join"}, {"host", "init"}} {
		if err := run(args); err == nil {
			t.Errorf("run(%q) succeeded", args)
		}
	}
}

func TestSetupHost(t *testing.T) {
	t.Setenv("CHIT_JOIN_FILE", "")
	t.Setenv("CHIT_HUB", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "chit", "host.json")
	code := hostConfig{Hub: "https://chit.example.com", Token: "chit_host_abc", AccessID: "id.access", AccessSecret: "s3cret"}

	// The first time, it reads the join code from standard input and saves it.
	cfg, err := setupHost(path, []string{"relative/dir"}, "45m", stdinWith(t, joinCode(code)+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != code.Token || cfg.AccessSecret != code.AccessSecret || len(cfg.Roots) != 1 || !filepath.IsAbs(cfg.Roots[0]) {
		t.Errorf("config = %+v", cfg)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("saved config: %v, %v", fi, err)
	}
	// Later, it doesn't ask, and keeps what it saved.
	cfg, err = setupHost(path, nil, "", stdinWith(t, ""))
	if err != nil || cfg.Token != code.Token || cfg.IdleTimeout != "45m" {
		t.Errorf("second run = %+v, %v", cfg, err)
	}
	// No code, or a bad one, is an error.
	if _, err := setupHost(filepath.Join(dir, "other.json"), nil, "", stdinWith(t, "")); err == nil {
		t.Error("an empty join code was accepted")
	}
	if _, err := setupHost(filepath.Join(dir, "other.json"), nil, "", stdinWith(t, "chit_join_garbage\n")); err == nil {
		t.Error("a bad join code was accepted")
	}

	// A service names a file with the code, which chit reads but never writes.
	jf := filepath.Join(dir, "join-code")
	other := code
	other.Token = "chit_host_fromfile"
	os.WriteFile(jf, []byte(joinCode(other)), 0o600)
	t.Setenv("CHIT_JOIN_FILE", jf)
	svc := filepath.Join(dir, "svc.json")
	cfg, err = setupHost(svc, nil, "10m", stdinWith(t, ""))
	if err != nil || cfg.Token != "chit_host_fromfile" || cfg.joinFile != jf {
		t.Errorf("from the join file = %+v, %v", cfg, err)
	}
	if _, err := os.Stat(svc); !os.IsNotExist(err) {
		t.Error("credentials from a join file were saved")
	}
	if err := cfg.save(); err == nil {
		t.Error("save succeeded for credentials from a join file")
	}
}

func TestRotate(t *testing.T) {
	t.Setenv("CHIT_JOIN_FILE", "")
	path := filepath.Join(t.TempDir(), "host.json")
	c := hostConfig{Hub: "https://hub", Token: "chit_host_old", AccessID: "old.access", AccessSecret: "old", path: path}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	h, err := newHost(c)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.rpc("rotate", json.RawMessage(`{"token":"chit_host_new","access_client_id":"new.access","access_client_secret":"new"}`))
	if err != nil || res.(map[string]any)["saved"] != true {
		t.Fatalf("rotate = %v, %v", res, err)
	}
	saved, err := loadHostConfig(path)
	if err != nil || saved.Token != "chit_host_new" || saved.AccessSecret != "new" || saved.Hub != "https://hub" {
		t.Errorf("after rotating, the saved config is %+v, %v", saved, err)
	}
	if got := h.config(); got.Token != "chit_host_new" {
		t.Errorf("the running host still uses %s", got.Token)
	}
	if _, err := h.rpc("rotate", json.RawMessage(`{"token":"bogus"}`)); err == nil {
		t.Error("rotating to a bad token succeeded")
	}
	// Credentials from a join file are used but can't be saved; the hub hears why.
	h.cfg.joinFile = "/etc/chit/code"
	res, err = h.rpc("rotate", json.RawMessage(`{"token":"chit_host_newer"}`))
	if err != nil || res.(map[string]any)["saved"] != false || h.config().Token != "chit_host_newer" {
		t.Errorf("rotate with a join file = %v, %v", res, err)
	}
}

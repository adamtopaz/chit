package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeNix puts a nix on the PATH whose build makes a chit that says it's
// version v, linked where --out-link says.
func fakeNix(t *testing.T, v string) {
	t.Helper()
	bin := t.TempDir()
	store := t.TempDir()
	script := `#!/bin/sh
link=""
while [ $# -gt 0 ]; do
  case "$1" in --out-link) link="$2"; shift ;; esac
  shift
done
out="` + store + `/chit-` + v + `"
mkdir -p "$out/bin"
printf '#!/bin/sh\necho "chit ` + v + ` (test)"\n' > "$out/bin/chit"
chmod +x "$out/bin/chit"
ln -sfn "$out" "$link"
`
	if err := os.WriteFile(filepath.Join(bin, "nix"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestUpdater(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Nothing newer at the flake: no update, and none at start either.
	fakeNix(t, version)
	updateRetry = 50 * time.Millisecond
	defer func() { updateRetry = time.Hour }()
	u := newUpdater("github:example/chit")
	u.hubVersion("99.0.0")
	short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	if path := u.run(short, func() bool { return true }); path != "" {
		t.Errorf("updated to %s with nothing newer", path)
	}
	stop()
	if p := u.latest(); p != "" {
		t.Errorf("latest = %s, with nothing newer built", p)
	}

	// Something newer: it waits for the agents to be idle, then updates.
	fakeNix(t, "99.0.0")
	var busy atomic.Bool
	busy.Store(true)
	done := make(chan string, 1)
	go func() { done <- u.run(ctx, func() bool { return !busy.Load() }) }()
	select {
	case p := <-done:
		t.Fatalf("updated to %s while agents were busy", p)
	case <-time.After(200 * time.Millisecond):
	}
	busy.Store(false)
	u.hubVersion("99.0.1") // wakes it, rather than waiting 30s
	var path string
	select {
	case path = <-done:
	case <-ctx.Done():
		t.Fatal("no update")
	}
	if !strings.HasSuffix(path, "/chit-99.0.0/bin/chit") {
		t.Errorf("update = %q", path)
	}
	// The build is kept: a host starting later runs it.
	if p := u.latest(); p != path {
		t.Errorf("latest = %q, want %q", p, path)
	}

	// A hub no newer than this host: nothing to do.
	u2 := newUpdater("github:example/chit")
	u2.hubVersion(version)
	short, stop = context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if p := u2.run(short, func() bool { return true }); p != "" {
		t.Errorf("updated to %s with the hub no newer", p)
	}
}

func TestAllIdle(t *testing.T) {
	h := &host{agents: map[string]*agent{"a": {status: "idle"}, "b": {status: "stopped"}}}
	if !h.allIdle() {
		t.Error("idle agents aren't idle")
	}
	for _, st := range []string{"working", "approval", "background", "starting"} {
		h.agents["c"] = &agent{status: st}
		if h.allIdle() {
			t.Errorf("an agent %s is idle", st)
		}
	}
}

// A build that was being tried when another chit started failed: it's noted
// as bad, and neither started on nor updated to again.
func TestUpdateTrials(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	updateRetry = 50 * time.Millisecond
	defer func() { updateRetry = time.Hour }()
	fakeNix(t, "99.0.0")
	u := newUpdater("github:example/chit")
	u.hubVersion("99.0.0")
	path := u.run(ctx, func() bool { return true })
	if path == "" {
		t.Fatal("no update")
	}

	// The host switches to it, which crashes: systemd starts this chit again.
	if err := u.try(path); err != nil {
		t.Fatal(err)
	}
	u2 := newUpdater("github:example/chit")
	if u2.checkTrial() {
		t.Error("this chit thinks it's on trial")
	}
	if !u2.isBad(path) || u2.trying() != "" {
		t.Errorf("bad = %v, trying = %q", u2.isBad(path), u2.trying())
	}
	if p := u2.latest(); p != "" {
		t.Errorf("started on the failed build %s", p)
	}
	// Updating finds the same build: it's skipped.
	u2.hubVersion("99.0.0")
	short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	if p := u2.run(short, func() bool { return true }); p != "" {
		t.Errorf("updated to the failed build %s", p)
	}

	// A build on trial that's this chit passes when it says so.
	me := self()
	if err := u2.try(me); err != nil {
		t.Fatal(err)
	}
	if !u2.checkTrial() {
		t.Error("this chit, on trial, doesn't know it")
	}
	u2.passed()
	if u2.trying() != "" || u2.isBad(me) {
		t.Errorf("after passing: trying = %q, bad = %v", u2.trying(), u2.isBad(me))
	}
}

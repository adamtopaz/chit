package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func noneBusy() []string { return nil }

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
	if path := u.run(short, noneBusy); path != "" {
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
	go func() {
		done <- u.run(ctx, func() []string {
			if busy.Load() {
				return []string{"a"}
			}
			return nil
		})
	}()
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
	if p := u2.run(short, noneBusy); p != "" {
		t.Errorf("updated to %s with the hub no newer", p)
	}
}

func TestBusyAgents(t *testing.T) {
	h := &host{agents: map[string]*agent{"a": {id: "a", status: "idle"}, "b": {id: "b", status: "stopped"}}}
	if b := h.busyAgents(); len(b) != 0 {
		t.Errorf("idle agents are busy: %v", b)
	}
	for _, st := range []string{"working", "approval", "background", "starting"} {
		h.agents["c"] = &agent{id: "c", status: st}
		if b := h.busyAgents(); len(b) != 1 || b[0] != "c" {
			t.Errorf("an agent %s: busy = %v", st, b)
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
	path := u.run(ctx, noneBusy)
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
	if p := u2.run(short, noneBusy); p != "" {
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

// Asked to update now, the host updates whatever its agents are doing, and
// tells the hub how it goes, with the agents whose turns it stops. Asked to
// update when they're idle, it tries again at once after a failure.
func TestUpdateNow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	var states []string
	var cut []string
	report := func(state, note string, busy []string) {
		mu.Lock()
		defer mu.Unlock()
		states = append(states, state)
		if state == "switching" {
			cut = busy
		}
	}
	busy := func() []string { return []string{"a", "b"} }

	// A build that fails: told, and not forced again.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "nix"), []byte("#!/bin/sh\necho no network >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	u := newUpdater("github:example/chit")
	u.report = report
	u.hubVersion("99.0.0")
	u.ask(true, false)
	short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	if p := u.run(short, busy); p != "" {
		t.Errorf("updated to %s with a failed build", p)
	}
	stop()
	mu.Lock()
	if len(states) < 2 || states[0] != "building" || states[1] != "failed" {
		t.Errorf("states = %v", states)
	}
	states = nil
	mu.Unlock()
	if u.isForced() {
		t.Error("still forced after a failed update")
	}

	// Busy agents: it waits, until asked to update now.
	fakeNix(t, "99.0.0")
	done := make(chan string, 1)
	go func() { done <- u.run(ctx, busy) }()
	select {
	case p := <-done:
		t.Fatalf("updated to %s while agents were busy", p)
	case <-time.After(200 * time.Millisecond):
	}
	u.ask(true, false)
	var path string
	select {
	case path = <-done:
	case <-ctx.Done():
		t.Fatal("no update")
	}
	if !strings.HasSuffix(path, "/chit-99.0.0/bin/chit") {
		t.Errorf("update = %q", path)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(states) != 2 || states[0] != "building" || states[1] != "switching" || len(cut) != 2 {
		t.Errorf("states = %v, cut = %v", states, cut)
	}
}

// The hub's update message reaches the updater; a host that doesn't update
// itself says so, as its hello does.
func TestUpdateMessage(t *testing.T) {
	h := testHost(t)
	var hello map[string]any
	json.Unmarshal(h.hello(), &hello)
	if hello["auto_update"] != false {
		t.Errorf("hello auto_update = %v", hello["auto_update"])
	}
	h.handle(hubMessage{Type: "update", Now: true})
	if m := next(t, h, "update_state"); m["state"] != "manual" {
		t.Errorf("update_state = %v", m)
	}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h.upd = newUpdater("github:example/chit")
	json.Unmarshal(h.hello(), &hello)
	if hello["auto_update"] != true {
		t.Errorf("hello auto_update = %v", hello["auto_update"])
	}
	h.handle(hubMessage{Type: "update", Now: true})
	if !h.upd.isForced() {
		t.Error("update now didn't force it")
	}
	select {
	case <-h.upd.wake:
	default:
		t.Error("update now didn't wake the updater")
	}
	h.handle(hubMessage{Type: "update", Cancel: true})
	if h.upd.isForced() {
		t.Error("still forced after it was called off")
	}
	h.handle(hubMessage{Type: "update"})
	if h.upd.isForced() {
		t.Error("forced by a request to update when idle")
	}
}

// flush waits for what's queued to be written to the hub, so a host about to
// switch to a new chit tells the hub first.
func TestFlush(t *testing.T) {
	got := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				got <- fmt.Sprint(m["type"])
			}
		}
	}))
	defer srv.Close()
	h, err := newHost(hostConfig{Hub: srv.URL, Token: "chit_host_x", IdleTimeout: "1h"})
	if err != nil {
		t.Fatal(err)
	}
	h.limitsProbed = time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.connect(ctx)
	if typ := <-got; typ != "hello" {
		t.Fatalf("first message: %s", typ)
	}
	h.send(map[string]any{"type": "update_state", "state": "switching"})
	start := time.Now()
	h.flush(3 * time.Second)
	if took := time.Since(start); took > time.Second {
		t.Errorf("flush took %v", took)
	}
	cancel()
	select {
	case typ := <-got:
		if typ != "update_state" {
			t.Errorf("got %s", typ)
		}
	case <-time.After(2 * time.Second):
		t.Error("the hub never heard")
	}
	// With nothing to write it to, flush gives up in time.
	h2, _ := newHost(hostConfig{Hub: srv.URL, Token: "chit_host_x", IdleTimeout: "1h"})
	h2.send(map[string]any{"type": "x"})
	start = time.Now()
	h2.flush(200 * time.Millisecond)
	if took := time.Since(start); took < 150*time.Millisecond || took > time.Second {
		t.Errorf("flush with no connection took %v", took)
	}
}

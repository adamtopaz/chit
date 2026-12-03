package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Automatic updates. With --auto-update, a host that systemd runs (as a user
// or system service) updates itself to the hub's release: when the hub runs a
// newer chit than this, and all of its agents are idle, it builds the new
// chit with Nix while still running, and only if that worked, and is newer,
// does it disconnect, stop its agents' processes and run the new chit in its
// place. Each agent resumes its session at its next message. A host started
// by hand never updates itself.
//
// The build is kept as a link in chit's state folder, which also keeps Nix
// from collecting it, so after a reboot the host starts on the latest build
// at once.

// defaultUpdateFlake is where updates come from. The host names it, never the
// hub: what a host runs is the machine's decision.
const defaultUpdateFlake = "github:adamtopaz/chit"

// updateRetry is how long the host waits after an update that failed, or
// found nothing newer, before trying again (sooner if the hub's version
// changes).
var updateRetry = time.Hour

type updater struct {
	flake string
	link  string // the latest build, a Nix out-link (and so a garbage collection root)

	mu   sync.Mutex
	hub  string // the hub's version, as it last said
	wake chan struct{}
}

func newUpdater(flake string) *updater {
	return &updater{flake: flake, link: filepath.Join(stateDir(), "auto-update"), wake: make(chan struct{}, 1)}
}

// stateDir is chit's folder for state it keeps: $XDG_STATE_HOME/chit.
func stateDir() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "chit")
}

// underSystemd says whether systemd runs this process as a service.
func underSystemd() bool { return os.Getenv("INVOCATION_ID") != "" }

// hubVersion tells the updater the hub's version, from its sync message.
func (u *updater) hubVersion(v string) {
	u.mu.Lock()
	changed := v != u.hub
	u.hub = v
	u.mu.Unlock()
	if changed {
		select {
		case u.wake <- struct{}{}:
		default:
		}
	}
}

// wait waits for d, the hub's version to change, or ctx to end, which it
// reports.
func (u *updater) wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-u.wake:
	case <-time.After(d):
	}
	return true
}

// run updates the host once there's something newer and its agents are idle,
// returning the path of the new chit to run; or "" when ctx ends.
func (u *updater) run(ctx context.Context, idle func() bool) string {
	for {
		u.mu.Lock()
		hub := u.hub
		u.mu.Unlock()
		if hub == "" || compareVersions(version, hub) >= 0 {
			if !u.wait(ctx, 24*time.Hour) {
				return ""
			}
			continue
		}
		if !idle() {
			if !u.wait(ctx, 30*time.Second) {
				return ""
			}
			continue
		}
		log.Printf("the hub runs chit %s: building it from %s, to update this host when its agents are idle", hub, u.flake)
		path, got, err := u.build(ctx)
		if ctx.Err() != nil {
			return ""
		}
		switch {
		case err != nil:
			log.Printf("couldn't update chit: %v; trying again in %v", err, updateRetry)
		case compareVersions(got, version) <= 0:
			log.Printf("the newest chit at %s is %s, no newer than this; trying again in %v", u.flake, got, updateRetry)
		default:
			// A turn may have started during the build.
			for !idle() {
				if !u.wait(ctx, 30*time.Second) {
					return ""
				}
			}
			log.Printf("updating to chit %s; its agents' sessions resume at their next messages", got)
			return path
		}
		if !u.wait(ctx, updateRetry) {
			return ""
		}
	}
}

// build builds chit from the flake, keeping the result as the updater's link,
// and returns the new chit's path and version.
func (u *updater) build(ctx context.Context) (string, string, error) {
	nix, err := exec.LookPath("nix")
	if err != nil {
		return "", "", errors.New("nix isn't on the PATH")
	}
	if err := os.MkdirAll(filepath.Dir(u.link), 0o700); err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, nix, "--extra-experimental-features", "nix-command flakes",
		"build", "--refresh", "--out-link", u.link, u.flake)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("nix build %s: %v: %s", u.flake, err, truncate(strings.TrimSpace(string(out)), 500))
	}
	return built(u.link)
}

// built returns the chit a link points to, and its version.
func built(link string) (string, string, error) {
	dir, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, "bin", "chit")
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		return "", "", fmt.Errorf("%s version: %v", path, err)
	}
	// "chit 2.0.12 (abc1234)"
	f := strings.Fields(string(out))
	if len(f) < 2 || f[0] != "chit" {
		return "", "", fmt.Errorf("%s version said %q", path, truncate(string(out), 100))
	}
	return path, f[1], nil
}

// latest returns the chit an earlier update built, if it's newer than this
// one, to run in its place when the host starts: say, after a reboot, if the
// service still names an older chit.
func (u *updater) latest() string {
	path, v, err := built(u.link)
	if err != nil || compareVersions(v, version) <= 0 {
		return ""
	}
	self, _ := os.Executable()
	if self != "" {
		if s, err := filepath.EvalSymlinks(self); err == nil && s == path {
			return ""
		}
	}
	return path
}

// idle says whether none of the host's agents is in a turn, waiting for the
// human, or running background work.
func (h *host) allIdle() bool {
	h.mu.Lock()
	all := make([]*agent, 0, len(h.agents))
	for _, a := range h.agents {
		all = append(all, a)
	}
	h.mu.Unlock()
	for _, a := range all {
		a.mu.Lock()
		st := a.status
		a.mu.Unlock()
		switch st {
		case "starting", "working", "approval", "background":
			return false
		}
	}
	return true
}

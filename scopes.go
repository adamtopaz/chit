package main

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Agents' scopes: when systemd runs chit host, each agent's process runs in a
// systemd scope of its own (chit-<agent>-<random>.scope), with the commands it
// starts, rather than in the host's service. Memory then counts per agent,
// and when the kernel kills a process for want of memory, the rest go on:
// systemd's default OOM policy would otherwise stop the host's whole service,
// with every agent's work (issue #10). Each scope is bound to the host's
// service, so stopping or restarting it stops them, as before.

// agentScopes is the host's service unit, such as chit-host.service, whose
// agents run in scopes, or "" if they don't. setupScopes sets it.
var agentScopes string

// scopeOOMContinue says whether scopes take OOMPolicy=continue (systemd 253
// and later): a killed process alone ends, not its agent's whole scope.
var scopeOOMContinue bool

// setupScopes decides whether agents run in scopes: only under systemd, in a
// service, with a user manager systemd-run can reach.
func setupScopes() {
	if !underSystemd() || os.Getenv("CHIT_NO_SCOPES") != "" {
		return
	}
	unit := ownUnit()
	if unit == "" {
		return
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		log.Printf("agents run in the host's service: no systemd-run (%v)", err)
		return
	}
	try := func(oom bool) bool {
		cmd := exec.Command("systemd-run", append(scopeArgs(unit, "chit-probe-"+randomHex(4), oom), "true")...)
		out, err := cmd.CombinedOutput()
		if err != nil && oom {
			return false
		}
		if err != nil {
			log.Printf("agents run in the host's service: systemd-run can't make scopes (%v: %s)", err, strings.TrimSpace(string(out)))
		}
		return err == nil
	}
	switch {
	case try(true):
		agentScopes, scopeOOMContinue = unit, true
	case try(false):
		agentScopes = unit
	default:
		return
	}
	log.Printf("agents run in scopes of their own, bound to %s", unit)
}

// ownUnit is the systemd service this process runs in, from its cgroup.
func ownUnit() string {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		path := parts[2]
		if name := path[strings.LastIndex(path, "/")+1:]; strings.HasSuffix(name, ".service") {
			return name
		}
	}
	return ""
}

// scopeArgs are systemd-run's arguments to run a command in a scope bound to
// the host's unit; the command follows them.
func scopeArgs(hostUnit, name string, oomContinue bool) []string {
	args := []string{"--user", "--scope", "--quiet", "--collect", "--unit=" + name,
		"--description=chit agent " + strings.TrimPrefix(name, "chit-"),
		"-p", "BindsTo=" + hostUnit, "-p", "After=" + hostUnit}
	if oomContinue {
		args = append(args, "-p", "OOMPolicy=continue")
	}
	return append(args, "--")
}

var unitUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// inScope makes cmd run in a scope of its own for the agent, if agents run
// in scopes. systemd-run makes the scope and then becomes the command, so the
// process, its pipes and its environment are as they'd be without it.
func inScope(cmd *exec.Cmd, agent string) {
	if agentScopes == "" || agent == "" || cmd.Err != nil {
		return
	}
	name := strings.Trim(unitUnsafe.ReplaceAllString(agent, "_"), "_")
	if len(name) > 40 {
		name = name[:40]
	}
	run, err := exec.LookPath("systemd-run")
	if err != nil {
		return
	}
	args := append(scopeArgs(agentScopes, "chit-"+name+"-"+randomHex(3), scopeOOMContinue), cmd.Path)
	cmd.Args = append(args, cmd.Args[1:]...)
	cmd.Args = append([]string{run}, cmd.Args...)
	cmd.Path = run
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

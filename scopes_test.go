package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestInScope(t *testing.T) {
	saved, savedOOM := agentScopes, scopeOOMContinue
	defer func() { agentScopes, scopeOOMContinue = saved, savedOOM }()

	// Not under systemd: as it is.
	agentScopes = ""
	cmd := exec.Command("sh", "-c", "true")
	inScope(cmd, "dev")
	if filepath := cmd.Path; !strings.HasSuffix(filepath, "/sh") || len(cmd.Args) != 3 {
		t.Errorf("without scopes: %s %v", cmd.Path, cmd.Args)
	}

	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skip("no systemd-run here")
	}
	agentScopes, scopeOOMContinue = "chit-host.service", true
	cmd = exec.Command("sh", "-c", "echo hi")
	sh := cmd.Path
	inScope(cmd, "my agent/../x")
	args := strings.Join(cmd.Args, " ")
	if !strings.HasSuffix(cmd.Path, "/systemd-run") || cmd.Args[0] != cmd.Path ||
		!strings.Contains(args, " --unit=chit-my_agent_x-") || !strings.Contains(args, "BindsTo=chit-host.service") ||
		!strings.Contains(args, "OOMPolicy=continue") || !strings.HasSuffix(args, " -- "+sh+" -c echo hi") {
		t.Errorf("in a scope: %s", args)
	}
	// A command chit can't find stays as it is, to fail as it would.
	cmd = exec.Command("no-such-command-chit")
	inScope(cmd, "dev")
	if slices.Contains(cmd.Args, "--scope") {
		t.Errorf("a missing command: %v", cmd.Args)
	}
	// Probes and other short commands aren't an agent's.
	cmd = exec.Command("sh")
	inScope(cmd, "")
	if cmd.Path != sh {
		t.Errorf("no agent: %v", cmd.Args)
	}
}

func TestOwnUnit(t *testing.T) {
	if _, err := os.Stat("/proc/self/cgroup"); err != nil {
		t.Skip()
	}
	// Whatever it is, it's a service or nothing.
	if u := ownUnit(); u != "" && !strings.HasSuffix(u, ".service") {
		t.Errorf("ownUnit = %q", u)
	}
}

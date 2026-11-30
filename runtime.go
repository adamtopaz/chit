package main

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// An agentRuntime is a coding agent that chit run can start in a session of its
// own, and resume in that session later. Its command is its name in runtimes.
type agentRuntime struct {
	// sessionArgs returns the arguments that resume session, or start it with
	// that ID if it doesn't exist yet, and whether they resume it.
	sessionArgs func(session string) (args []string, resume bool)
	// reserved are the runtime's own options for choosing a session. chit run
	// chooses the session itself, so it refuses them.
	reserved []string
}

var runtimes = map[string]agentRuntime{
	"claude": {
		sessionArgs: func(session string) ([]string, bool) {
			if claudeSessionExists(session) {
				return []string{"--resume", session}, true
			}
			return []string{"--session-id", session}, false
		},
		reserved: []string{"-c", "--continue", "-r", "--resume", "--session-id", "--fork-session", "--from-pr"},
	},
}

func runtimeNames() string {
	var names []string
	for name := range runtimes {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// reservedArg returns the first of args that chooses a session for rt, if any.
func (rt agentRuntime) reservedArg(args []string) string {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		name, _, _ := strings.Cut(arg, "=")
		if slices.Contains(rt.reserved, name) {
			return name
		}
	}
	return ""
}

// claudeSessionExists reports whether Claude Code has saved a transcript of
// session. It saves none until the first prompt, and --resume fails without one.
func claudeSessionExists(session string) bool {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		dir = filepath.Join(home, ".claude")
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "projects", "*", session+".jsonl"))
	return len(matches) > 0
}

// newSessionID returns a random UUID, which Claude Code requires of session IDs.
func newSessionID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 9562 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

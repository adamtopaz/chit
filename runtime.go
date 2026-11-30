package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// An agentRuntime is a coding agent that chit run can start. Each of its
// sessions is a chit agent, whose ID is the session's own ID.
type agentRuntime struct {
	title string // what to call it, such as "Claude Code"
	// sessions returns the n most recently used sessions saved on this machine
	// that were started in dir, most recent first, and how many there are.
	sessions func(dir string, n int) ([]session, int)
	// find returns the sessions saved on this machine, started anywhere, whose
	// IDs start with prefix.
	find func(prefix string) []session
	// currentTitle returns the title of session id, started in dir, or "".
	currentTitle func(id, dir string) string
	// args returns the arguments that resume session id, or start it if it
	// doesn't exist yet.
	args func(id string, exists bool) []string
	// reserved are the runtime's own options for choosing a session. chit run
	// chooses the session itself, so it refuses them.
	reserved []string
	// addHook returns args with options that make the runtime run
	// chit hook RUNTIME, with chit at path chit, when it switches sessions.
	addHook func(chit string, args []string) ([]string, error)
	// hook handles the hook event in input for agent c, and returns what to tell
	// the agent, if anything.
	hook func(ctx context.Context, c *client, input []byte) string
}

// A session is a runtime session saved on this machine.
type session struct {
	ID       string
	Dir      string // the directory it was started in, which it runs in
	Title    string
	Modified time.Time
	Recent   []string // its last few messages, one line each
}

var runtimes = map[string]agentRuntime{
	"claude": claudeRuntime,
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

// newSessionID returns a random UUID, which Claude Code requires of session IDs.
func newSessionID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 9562 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// shortID shortens a UUID to its first 8 characters, plenty to send to it by.
func shortID(id string) string {
	if len(id) == 36 && id[8] == '-' {
		return id[:8]
	}
	return id
}

// agentLabel names an agent for people: its name and short ID, or just the ID.
func agentLabel(id, name string) string {
	if name != "" {
		return name + " (" + shortID(id) + ")"
	}
	return shortID(id)
}

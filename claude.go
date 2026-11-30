package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// claudeRuntime runs Claude Code. It saves each session's transcript as
// ~/.claude/projects/PROJECT/ID.jsonl, where PROJECT stands for the directory
// the session started in, and saves none until the session's first prompt.
var claudeRuntime = agentRuntime{
	title:    "Claude Code",
	sessions: claudeSessions,
	find:     claudeFind,
	currentTitle: func(id, dir string) string {
		s, err := readClaudeSession(filepath.Join(claudeProject(dir), id+".jsonl"))
		if err != nil {
			return ""
		}
		return s.Title
	},
	args: func(id string, exists bool) []string {
		if exists {
			return []string{"--resume", id}
		}
		return []string{"--session-id", id}
	},
	reserved: []string{"-c", "--continue", "-r", "--resume", "--session-id", "--fork-session", "--from-pr"},
	addHook:  claudeAddHook,
	hook:     claudeHook,
}

// claudeAddHook returns args with a --settings that adds a SessionStart hook
// running chit hook claude. Claude Code runs it when a session starts, and when
// /clear or /resume switches to another. Claude Code heeds only the last
// --settings, so if args have their own, it adds the hook to those settings.
func claudeAddHook(chit string, args []string) ([]string, error) {
	settings := map[string]any{}
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		val, ok := strings.CutPrefix(arg, "--settings=")
		if !ok && arg == "--settings" && i+1 < len(args) {
			val, ok = args[i+1], true
			i++
		}
		if !ok {
			rest = append(rest, arg)
			continue
		}
		b := []byte(val)
		if !strings.HasPrefix(strings.TrimSpace(val), "{") {
			var err error
			if b, err = os.ReadFile(val); err != nil {
				return nil, err
			}
		}
		settings = map[string]any{}
		if err := json.Unmarshal(b, &settings); err != nil {
			return nil, fmt.Errorf("--settings %s: %w", val, err)
		}
	}
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		hooks = map[string]any{}
		settings["hooks"] = hooks
	}
	start, _ := hooks["SessionStart"].([]any)
	command := "'" + strings.ReplaceAll(chit, "'", `'\''`) + "' hook claude"
	hooks["SessionStart"] = append(start, map[string]any{
		"hooks": []any{map[string]any{"type": "command", "command": command}},
	})
	b, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	return append([]string{"--settings", string(b)}, rest...), nil
}

// claudeHook handles a Claude Code hook event. On SessionStart, it moves the run
// to the session Claude Code is now in, which differs from the run's after
// /clear or /resume, and tells the agent its new identity. Claude Code adds
// what a SessionStart hook prints to the agent's context.
func claudeHook(ctx context.Context, c *client, input []byte) string {
	var ev struct {
		Event     string `json:"hook_event_name"`
		SessionID string `json:"session_id"`
		Cwd       string `json:"cwd"`
	}
	if json.Unmarshal(input, &ev) != nil || ev.Event != "SessionStart" || ev.SessionID == "" {
		return ""
	}
	a := Agent{ID: ev.SessionID, Dir: ev.Cwd}
	if found := claudeFind(ev.SessionID); len(found) == 1 {
		a.Dir, a.Title = cmp.Or(found[0].Dir, a.Dir), found[0].Title
	}
	var r struct{ Agent, Name, From string }
	if err := c.do(ctx, "POST", "/v1/session/switch", a, &r); err != nil {
		return fmt.Sprintf("chit: couldn't make this session (%s) your chit identity, so other agents still "+
			"know you as your previous session: %v", ev.SessionID, err)
	}
	if r.From == r.Agent {
		return ""
	}
	name := ""
	if r.Name != "" {
		name = ", named " + r.Name
	}
	return fmt.Sprintf("chit: you are now agent %s%s, the session Claude Code switched to; messages to your "+
		"previous session (%s) stay with it.", r.Agent, name, shortID(r.From))
}

func claudeHome() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".claude"
	}
	return filepath.Join(home, ".claude")
}

// claudeProject is where Claude Code saves the transcripts of sessions started
// in dir: dir with every character but letters and digits replaced by '-'.
func claudeProject(dir string) string {
	name := []rune(dir)
	for i, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			name[i] = '-'
		}
	}
	return filepath.Join(claudeHome(), "projects", string(name))
}

func claudeSessions(dir string, n int) ([]session, int) {
	paths, _ := filepath.Glob(filepath.Join(claudeProject(dir), "*.jsonl"))
	type file struct {
		path string
		info os.FileInfo
	}
	var files []file
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil {
			files = append(files, file{p, info})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].info.ModTime().After(files[j].info.ModTime()) })
	var sessions []session
	for _, f := range files[:min(n, len(files))] {
		if s, err := readClaudeSession(f.path); err == nil {
			sessions = append(sessions, s)
		}
	}
	return sessions, len(files)
}

func claudeFind(prefix string) []session {
	paths, _ := filepath.Glob(filepath.Join(claudeHome(), "projects", "*", prefix+"*.jsonl"))
	var sessions []session
	for _, p := range paths {
		if s, err := readClaudeSession(p); err == nil {
			sessions = append(sessions, s)
		}
	}
	return sessions
}

// claudeEntry is the part of a transcript line that chit reads.
type claudeEntry struct {
	Type        string `json:"type"`
	Cwd         string `json:"cwd"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"` // set with /rename
	Message     struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

const (
	transcriptHead = 64 << 10  // read for the session's directory
	transcriptTail = 256 << 10 // read for its title and last messages
	recentMessages = 3
)

// readClaudeSession reads what chit shows of a session from its transcript: the
// directory it started in, from near the start, and its title and last few
// messages, from near the end. Transcripts can be large, so it reads no more.
func readClaudeSession(path string) (session, error) {
	f, err := os.Open(path)
	if err != nil {
		return session{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return session{}, err
	}
	s := session{ID: strings.TrimSuffix(filepath.Base(path), ".jsonl"), Modified: info.ModTime()}

	head := make([]byte, min(info.Size(), transcriptHead))
	n, _ := io.ReadFull(f, head)
	for _, e := range claudeEntries(head[:n], false) {
		if e.Cwd != "" {
			s.Dir = e.Cwd
			break
		}
	}

	start := max(0, info.Size()-transcriptTail)
	tail := make([]byte, info.Size()-start)
	n, _ = f.ReadAt(tail, start)
	var aiTitle, customTitle, cwd string
	lastPrompt := -1
	for _, e := range claudeEntries(tail[:n], start > 0) {
		switch {
		case e.Type == "ai-title" && e.AITitle != "":
			aiTitle = e.AITitle
		case e.Type == "custom-title" && e.CustomTitle != "":
			customTitle = e.CustomTitle
		case (e.Type == "user" || e.Type == "assistant") && !e.IsSidechain && !e.IsMeta:
			if text := claudeText(e.Message.Content); text != "" {
				who := "claude"
				if e.Type == "user" {
					who, lastPrompt = "you", len(s.Recent)
				}
				s.Recent = append(s.Recent, who+": "+text)
			}
		}
		if e.Cwd != "" {
			cwd = e.Cwd
		}
	}
	s.Title = cmp.Or(customTitle, aiTitle)
	s.Dir = cmp.Or(s.Dir, cwd)
	// The last few messages, starting with the last prompt if it's too far back.
	if keep := len(s.Recent) - recentMessages; lastPrompt >= 0 && lastPrompt < keep {
		s.Recent = append([]string{s.Recent[lastPrompt]}, s.Recent[keep+1:]...)
	} else {
		s.Recent = s.Recent[max(0, keep):]
	}
	return s, nil
}

// claudeEntries parses the transcript lines in b. If partial, b starts in the
// middle of a line, which it skips.
func claudeEntries(b []byte, partial bool) []claudeEntry {
	if partial {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	var entries []claudeEntry
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, len(b)+1)
	for sc.Scan() {
		var e claudeEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			entries = append(entries, e)
		}
	}
	return entries
}

// claudeText returns the text of a message's content on one line, shortened,
// or "" if it has none worth showing: only tool calls and results, say, or text
// that Claude Code wrapped in tags, such as a slash command or shell output.
func claudeText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) != nil {
		var blocks []struct{ Type, Text string }
		if json.Unmarshal(content, &blocks) != nil {
			return ""
		}
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		text = strings.Join(parts, " ")
	}
	text = strings.Join(strings.Fields(text), " ")
	if strings.HasPrefix(text, "<") {
		return ""
	}
	return truncate(text, 100)
}

// truncate shortens s to at most n characters, ending it with an ellipsis if it
// was longer.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

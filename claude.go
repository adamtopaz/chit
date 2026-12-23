package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// claudeRuntime runs Claude Code headless: one `claude -p` process per running
// agent, driven with JSON lines on its stdin and stdout (stream-json). Claude
// asks chit host for permission to use tools, and takes live settings changes,
// as control requests: the protocol the Claude Agent SDK speaks to Claude Code.
type claudeRuntime struct{}

func (claudeRuntime) Name() string  { return "claude" }
func (claudeRuntime) Title() string { return "Claude Code" }

// claudeCommand is the claude executable; CHIT_CLAUDE overrides it.
func claudeCommand() string { return cmp.Or(os.Getenv("CHIT_CLAUDE"), "claude") }

func (claudeRuntime) Version() string {
	out, err := exec.Command(claudeCommand(), "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// claudeModelList is what Claude Code says about its models.
type claudeModelList struct {
	names   []string // full model names, such as claude-opus-5-5
	efforts []string // the reasoning efforts any of them supports
	def     string   // the model Claude Code uses when none is set
}

// claudeModels caches the list. Getting it starts claude, so it's done once,
// and again only after Claude Code is upgraded (ForgetModels).
var claudeModels struct {
	mu     sync.Mutex
	loaded bool
	list   claudeModelList
}

func loadClaudeModels() claudeModelList {
	claudeModels.mu.Lock()
	defer claudeModels.mu.Unlock()
	if !claudeModels.loaded {
		claudeModels.list, claudeModels.loaded = fetchClaudeModels(), true
	}
	return claudeModels.list
}

// ForgetModels drops the cached list, so it's asked for again.
func (claudeRuntime) ForgetModels() {
	claudeModels.mu.Lock()
	claudeModels.loaded = false
	claudeModels.mu.Unlock()
}

// fetchClaudeModels asks Claude Code for its models, as the Agent SDK does:
// it starts claude headless and sends the initialize control request, whose
// reply lists them. That sends no prompt, so it costs nothing, and the
// session isn't saved. It returns an empty list if claude doesn't answer.
func fetchClaudeModels() claudeModelList {
	var list claudeModelList
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claudeCommand(), "-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--no-session-persistence", "--strict-mcp-config")
	cmd.Dir = os.TempDir()
	cmd.Env = envWithout(os.Environ(), "CHIT_")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return list
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return list
	}
	defer func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
	}()
	fmt.Fprintln(stdin, `{"type":"control_request","request_id":"chit-models","request":{"subtype":"initialize"}}`)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var msg struct {
			Type     string
			Response struct {
				Subtype   string
				RequestID string `json:"request_id"`
				Response  struct {
					Models []struct {
						Value                 string
						ResolvedModel         string   `json:"resolvedModel"`
						SupportedEffortLevels []string `json:"supportedEffortLevels"`
					}
				}
			}
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.Type != "control_response" || msg.Response.RequestID != "chit-models" {
			continue
		}
		if msg.Response.Subtype != "success" {
			return list
		}
		seen := map[string]bool{}
		for _, m := range msg.Response.Response.Models {
			name := cmp.Or(m.ResolvedModel, m.Value)
			if m.Value == "default" {
				list.def = name
			}
			if name != "" && !seen[name] {
				seen[name] = true
				list.names = append(list.names, name)
			}
			for _, e := range m.SupportedEffortLevels {
				if !slices.Contains(list.efforts, e) {
					list.efforts = append(list.efforts, e)
				}
			}
		}
		return list
	}
	return list
}

func (claudeRuntime) Settings() []Setting {
	models := loadClaudeModels()
	names := models.names
	if len(names) == 0 {
		names = []string{"fable", "opus", "sonnet", "haiku"} // claude didn't say; its aliases
	}
	efforts := models.efforts
	if len(efforts) == 0 {
		efforts = []string{"low", "medium", "high", "xhigh", "max"}
	}
	modelHelp := "A full model name, or an alias such as opus, which follows the latest model of its kind. Empty uses Claude Code's default"
	if models.def != "" {
		modelHelp += ", " + models.def
	}
	return []Setting{
		{Key: "model", Label: "Model", Type: "select", Options: append([]string{""}, names...),
			Custom: true, Live: true, Help: modelHelp + "."},
		{Key: "effort", Label: "Reasoning effort", Type: "select", Options: append([]string{""}, efforts...), Live: true},
		{Key: "permission_mode", Label: "Permission mode", Type: "select",
			Options: []string{"default", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions"}, Live: true,
			Help: "default asks you before each tool that needs permission."},
		{Key: "allowed_tools", Label: "Allowed tools", Type: "textarea",
			Help: "Permission rules to allow without asking, one per line, such as Bash(git diff *)."},
		{Key: "disallowed_tools", Label: "Disallowed tools", Type: "textarea", Help: "Permission rules to deny, one per line."},
		{Key: "instructions", Label: "Extra instructions", Type: "textarea", Help: "Added to the system prompt."},
		{Key: "args", Label: "Extra arguments", Type: "text", Help: "More claude command-line arguments, separated by spaces."},
	}
}

func (claudeRuntime) Sessions(dir string, n int) ([]SessionInfo, int) {
	return claudeSessions(dir, n)
}

// claudeArgs builds the command line for spec.
func claudeArgs(spec AgentSpec) []string {
	s := spec.Settings
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-prompts", "host", "--permission-prompt-tool", "stdio",
		// Use chit's current instructions on every start, not those recorded
		// when the session began.
		"--system-prompt-snapshot", "off"}
	if spec.SessionID != "" {
		args = append(args, "--resume", spec.SessionID)
	}
	if spec.AttachDir != "" {
		// The human's attachments: Claude may read them without asking.
		args = append(args, "--add-dir", spec.AttachDir)
	}
	for key, flag := range map[string]string{"model": "--model", "effort": "--effort", "permission_mode": "--permission-mode"} {
		if v := strings.TrimSpace(s[key]); v != "" {
			args = append(args, flag, v)
		}
	}
	if spec.MCPConfig != "" {
		args = append(args, "--mcp-config", spec.MCPConfig)
	}
	if prompt := strings.TrimSpace(spec.Instructions + "\n\n" + s["instructions"]); prompt != "" {
		args = append(args, "--append-system-prompt", prompt)
	}
	// chit's own tools never need approval.
	args = append(append(args, "--allowedTools", "mcp__chit"), lines(s["allowed_tools"])...)
	if d := lines(s["disallowed_tools"]); len(d) > 0 {
		args = append(append(args, "--disallowedTools"), d...)
	}
	return append(args, strings.Fields(s["args"])...)
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (claudeRuntime) Start(spec AgentSpec, ev Events) (Process, error) {
	cmd := exec.Command(claudeCommand(), claudeArgs(spec)...)
	inScope(cmd, spec.Name)
	cmd.Dir = spec.Dir
	// The agent gets none of chit's own settings, such as the machine's token.
	// It gets Claude Code's todo tools (TaskCreate, TaskUpdate), whose lists
	// the web app shows.
	cmd.Env = append(envWithout(os.Environ(), "CHIT_"), "CLAUDE_CODE_ENABLE_TODO_TOOLS=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p := &claudeProcess{
		cmd:       cmd,
		stdin:     stdin,
		ev:        ev,
		session:   spec.SessionID,
		approvals: map[string]claudeRequest{}, steers: map[string]string{}, foreground: map[string]bool{}, newTodos: map[string]string{},
		waiting: map[string]chan controlResult{},
		done:    make(chan struct{}),
		stderr:  &tailBuffer{max: 4096},
	}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting claude: %w", err)
	}
	read := make(chan struct{})
	go func() {
		p.read(stdout)
		p.dropSteers() // the process ended: steers it hadn't taken in wait for the next turn
		// Its tasks ended with it.
		p.mu.Lock()
		had := len(p.liveTasks) > 0
		p.liveTasks = nil
		p.mu.Unlock()
		if had {
			p.sendLive()
		}
		close(read)
	}()
	go p.fetchLimits()
	go func() {
		<-read // Wait closes stdout, so it must come after the last read
		if err := cmd.Wait(); err != nil {
			p.err = cmp.Or(strings.TrimSpace(p.stderr.String()), err.Error())
		}
		close(p.done)
	}()
	return p, nil
}

type claudeProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	ev     Events
	stderr *tailBuffer
	done   chan struct{}
	err    string

	wmu sync.Mutex // serializes writes to stdin

	mu        sync.Mutex
	session   string
	approvals map[string]claudeRequest // pending permission requests
	steers    map[string]string        // steered messages not yet taken in: their uuid -> the host's tag
	// Subagents running in the foreground, by their tool use's ID: a steer
	// moves them to the background first, or Claude would read it only once
	// they're done.
	foreground map[string]bool
	waiting    map[string]chan controlResult // our control requests, awaiting an answer
	seq        int
	interrupt  bool   // the current turn was interrupted
	model      string // the model's full name, as last reported
	inTurn     bool   // between a turn's init and its result
	blocked    *Limit // the usage limit that stops requests, while Claude says one does
	checking   bool   // checkTools is under way
	// What it's doing beside its replies (see Live): its todos, by number
	// (from TaskCreate) or from a TodoWrite, its tasks, and todos created
	// but not yet numbered, by their tool use's ID.
	todos     []Todo
	todoIDs   []string
	newTodos  map[string]string
	liveTasks []Task
	tasks     int // background tasks (shell commands, subagents) still running
}

func (p *claudeProcess) Done() <-chan struct{} { return p.done }
func (p *claudeProcess) Err() string           { return p.err }

func (p *claudeProcess) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.wmu.Lock()
	defer p.wmu.Unlock()
	_, err = p.stdin.Write(append(b, '\n'))
	return err
}

func (p *claudeProcess) Send(text string, images []string) error {
	return p.write(map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": claudeContent(text, images)},
		"parent_tool_use_id": nil,
	})
}

// claudeContent is a user message's content: the text, and the images Claude
// can read, inline.
func claudeContent(text string, images []string) any {
	var blocks []any
	for _, path := range images {
		if t, b := modelImage(path); t != "" {
			blocks = append(blocks, map[string]any{"type": "image",
				"source": map[string]any{"type": "base64", "media_type": t, "data": base64.StdEncoding.EncodeToString(b)}})
		}
	}
	if len(blocks) == 0 {
		return text
	}
	return append([]any{map[string]any{"type": "text", "text": text}}, blocks...)
}

// Steer sends a message into the turn under way: Claude reads it at its next
// step, after the tool it's running, and the turn goes on. ("now" would cancel
// the tools in flight.) Subagents in the foreground move to the background
// first, so the message needn't wait for them. Claude tells, by the message's
// uuid, whether it took the message in or dropped it.
func (p *claudeProcess) Steer(text, tag string, images []string) error {
	p.mu.Lock()
	inTurn := p.inTurn
	var fg []string
	for id := range p.foreground {
		fg = append(fg, id)
	}
	p.mu.Unlock()
	if !inTurn {
		return errNoTurn
	}
	for _, id := range fg {
		if _, err := p.controlWait(map[string]any{"subtype": "background_tasks", "tool_use_id": id}, 5*time.Second); err == nil {
			p.mu.Lock()
			delete(p.foreground, id)
			p.mu.Unlock()
		}
	}
	uuid := newUUID()
	p.mu.Lock()
	p.steers[uuid] = tag
	p.mu.Unlock()
	err := p.write(map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": claudeContent(text, images)},
		"parent_tool_use_id": nil,
		"priority":           "next",
		"uuid":               uuid,
	})
	if err != nil {
		p.mu.Lock()
		delete(p.steers, uuid)
		p.mu.Unlock()
	}
	return err
}

// sendLive reports what the agent is doing beside its replies. Call it
// without p.mu.
func (p *claudeProcess) sendLive() {
	p.mu.Lock()
	l := Live{Todos: append([]Todo{}, p.todos...), Tasks: append([]Task{}, p.liveTasks...)}
	p.mu.Unlock()
	p.ev.Live(l)
}

// task finds a task by its ID, adding it if new. Call it with p.mu held.
func (p *claudeProcess) task(id string) *Task {
	for i := range p.liveTasks {
		if p.liveTasks[i].ID == id {
			return &p.liveTasks[i]
		}
	}
	p.liveTasks = append(p.liveTasks, Task{ID: id, Status: "running", Started: time.Now().UnixMilli()})
	return &p.liveTasks[len(p.liveTasks)-1]
}

// taskEvent follows Claude's task events: a background command or subagent
// starting, progressing and ending.
func (p *claudeProcess) taskEvent(e claudeEvent) {
	if e.TaskID == "" || e.OwnedBySubagent {
		return
	}
	p.mu.Lock()
	t := p.task(e.TaskID)
	switch e.Subtype {
	case "task_started":
		t.Kind = map[string]string{"local_bash": "shell", "local_agent": "agent"}[e.TaskType]
		if t.Kind == "" {
			t.Kind = "other"
		}
		t.Description = truncate(e.Description, 200)
		t.Background = e.IsBackgrounded
	case "task_progress":
		progress := e.Description
		if e.LastToolName != "" {
			progress += " · " + e.LastToolName
		}
		t.Progress = truncate(progress, 200)
	case "task_updated":
		var patch struct {
			Status         string
			IsBackgrounded *bool `json:"is_backgrounded"`
		}
		json.Unmarshal(e.Patch, &patch)
		if patch.IsBackgrounded != nil {
			t.Background = *patch.IsBackgrounded
		}
		if patch.Status != "" && patch.Status != "running" && patch.Status != "pending" {
			t.Status = taskEnd(patch.Status)
		}
	case "task_notification":
		t.Status = taskEnd(e.Status)
		t.Summary = truncate(e.Summary, 300)
	}
	if t.Status != "running" && t.Ended == 0 {
		t.Ended = time.Now().UnixMilli()
	}
	p.mu.Unlock()
	p.sendLive()
}

func taskEnd(status string) string {
	switch status {
	case "completed", "failed":
		return status
	}
	return "stopped"
}

// todoTool follows Claude's todo tools: TaskCreate, numbered by its result;
// TaskUpdate, by number; and TodoWrite, the whole list. It reports whether
// the list changed.
func (p *claudeProcess) todoTool(name, id string, input json.RawMessage) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch name {
	case "TaskCreate":
		var in struct{ Subject string }
		json.Unmarshal(input, &in)
		p.newTodos[id] = in.Subject
		return false
	case "TaskUpdate":
		var in struct {
			TaskID          json.RawMessage `json:"taskId"`
			Status, Subject string
		}
		json.Unmarshal(input, &in)
		num := strings.Trim(string(in.TaskID), `"`)
		for i, n := range p.todoIDs {
			if n != num {
				continue
			}
			if in.Status == "deleted" {
				p.todos = append(p.todos[:i:i], p.todos[i+1:]...)
				p.todoIDs = append(p.todoIDs[:i:i], p.todoIDs[i+1:]...)
				return true
			}
			if in.Status != "" {
				p.todos[i].Status = in.Status
			}
			if in.Subject != "" {
				p.todos[i].Text = truncate(in.Subject, 200)
			}
			return true
		}
	case "TodoWrite":
		var in struct {
			Todos []struct{ Content, Status string }
		}
		json.Unmarshal(input, &in)
		p.todos, p.todoIDs = nil, nil
		for _, t := range in.Todos {
			p.todos = append(p.todos, Todo{Text: truncate(t.Content, 200), Status: t.Status})
			p.todoIDs = append(p.todoIDs, "")
		}
		return true
	}
	return false
}

var todoCreated = regexp.MustCompile(`^Task #(\w+) created`)

// todoResult numbers a todo TaskCreate made, from its result.
func (p *claudeProcess) todoResult(toolUseID, result string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	subject, ok := p.newTodos[toolUseID]
	if !ok {
		return false
	}
	delete(p.newTodos, toolUseID)
	m := todoCreated.FindStringSubmatch(strings.TrimSpace(result))
	if m == nil {
		return false
	}
	p.todos = append(p.todos, Todo{Text: truncate(subject, 200), Status: "pending"})
	p.todoIDs = append(p.todoIDs, m[1])
	return true
}

// fetchLimits asks Claude Code for the account's usage limits, as its /usage
// shows them. It costs no tokens.
func (p *claudeProcess) fetchLimits() {
	resp, err := p.controlWait(map[string]any{"subtype": "get_usage"}, 20*time.Second)
	if err != nil {
		return
	}
	if limits := claudeUsageLimits(resp); len(limits) > 0 {
		p.ev.Usage(Usage{Limits: limits})
	}
}

// claudeUsageLimits reads the answer to get_usage: the account's windows.
func claudeUsageLimits(resp json.RawMessage) []Limit {
	var r struct {
		Available bool                       `json:"rate_limits_available"`
		Limits    map[string]json.RawMessage `json:"rate_limits"`
	}
	if json.Unmarshal(resp, &r) != nil || !r.Available {
		return nil
	}
	var limits []Limit
	for _, key := range []string{"five_hour", "seven_day", "seven_day_opus", "seven_day_sonnet"} {
		var w *struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    string   `json:"resets_at"`
		}
		if json.Unmarshal(r.Limits[key], &w) != nil || w == nil || w.Utilization == nil {
			continue
		}
		l := Limit{Name: claudeLimitName(key), UsedPercent: *w.Utilization}
		if t, err := time.Parse(time.RFC3339Nano, w.ResetsAt); err == nil {
			l.ResetsAt = t.Unix()
		}
		limits = append(limits, l)
	}
	return limits
}

// fetchContext asks Claude Code how full the conversation's context is, as
// its /context shows it.
func (p *claudeProcess) fetchContext() {
	resp, err := p.controlWait(map[string]any{"subtype": "get_context_usage"}, 20*time.Second)
	if err != nil {
		return
	}
	var r struct {
		Total int64 `json:"totalTokens"`
		Max   int64 `json:"maxTokens"`
	}
	if json.Unmarshal(resp, &r) == nil && r.Max > 0 {
		p.ev.Usage(Usage{Context: &ContextUsage{Used: r.Total, Max: r.Max}})
	}
}

func claudeLimitName(key string) string {
	switch key {
	case "five_hour":
		return "5-hour"
	case "seven_day":
		return "Weekly"
	case "seven_day_opus":
		return "Weekly (Opus)"
	case "seven_day_sonnet":
		return "Weekly (Sonnet)"
	}
	return strings.ReplaceAll(key, "_", " ")
}

// rateLimits reads Claude's rate_limit_event: the account's windows, and
// whether one stops requests (without overage to fall back on).
func (p *claudeProcess) rateLimits(raw []byte) {
	var e struct {
		Info struct {
			Status         string
			ResetsAt       int64
			RateLimitType  string
			OverageStatus  string
			IsUsingOverage bool
			UnifiedWindows map[string]struct {
				Utilization float64
				ResetsAt    int64
				Status      string
			}
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return
	}
	in := e.Info
	overage := in.OverageStatus == "allowed" || in.OverageStatus == "allowed_warning" || in.IsUsingOverage
	var blocked *Limit
	if in.Status == "rejected" && !overage {
		blocked = &Limit{Name: claudeLimitName(in.RateLimitType), UsedPercent: 100, ResetsAt: in.ResetsAt, Blocked: true}
	}
	p.mu.Lock()
	p.blocked = blocked
	p.mu.Unlock()
	var limits []Limit
	for _, key := range []string{"five_hour", "seven_day", "seven_day_opus", "seven_day_sonnet"} {
		w, ok := in.UnifiedWindows[key]
		if !ok {
			continue
		}
		limits = append(limits, Limit{Name: claudeLimitName(key), UsedPercent: w.Utilization * 100, ResetsAt: w.ResetsAt,
			Blocked: w.Status == "rejected" && !overage})
	}
	if len(limits) > 0 {
		p.ev.Usage(Usage{Limits: limits})
	}
}

// steerDone records that Claude took in a steered message, or, if dropped,
// reports it undelivered.
func (p *claudeProcess) steerDone(uuid string, dropped bool) {
	p.mu.Lock()
	tag, ok := p.steers[uuid]
	delete(p.steers, uuid)
	p.mu.Unlock()
	if ok && dropped {
		p.ev.Undelivered(tag)
	}
}

func (p *claudeProcess) dropSteers() {
	p.mu.Lock()
	var tags []string
	for _, tag := range p.steers {
		tags = append(tags, tag)
	}
	p.steers = map[string]string{}
	p.mu.Unlock()
	for _, tag := range tags {
		p.ev.Undelivered(tag)
	}
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// claudeRequest is a permission request Claude waits on.
type claudeRequest struct {
	tool        string
	input       json.RawMessage
	suggestions json.RawMessage // permission updates Claude suggests for allowing it from now on
}

// approvalFor describes Claude's request to the human. AskUserQuestion is a
// question, and ExitPlanMode a plan to review; anything else asks whether
// Claude may use the tool.
func approvalFor(id, tool string, input json.RawMessage) ApprovalRequest {
	r := ApprovalRequest{ID: id, Tool: tool, Input: input, Kind: "tool", Session: true}
	switch tool {
	case "AskUserQuestion":
		var in struct {
			Questions []struct {
				Question, Header string
				MultiSelect      bool `json:"multiSelect"`
				Options          []Option
			}
		}
		json.Unmarshal(input, &in)
		for _, q := range in.Questions {
			if strings.TrimSpace(q.Question) == "" {
				continue
			}
			// Claude takes answers by the question's text, and lets the
			// human write their own.
			r.Questions = append(r.Questions, Question{ID: q.Question, Header: q.Header, Question: q.Question,
				Options: q.Options, Multi: q.MultiSelect, Other: true})
		}
		if len(r.Questions) > 0 {
			r.Kind, r.Session = "question", false
		}
	case "ExitPlanMode":
		var in struct{ Plan string }
		json.Unmarshal(input, &in)
		r.Kind, r.Session, r.Plan = "plan", false, in.Plan
	}
	return r
}

// sessionPermissions are the permission updates that allow a request for the
// rest of the session: what Claude suggests, kept to the session (Claude may
// suggest saving a rule in the project's settings), or else the whole tool.
func sessionPermissions(tool string, suggestions json.RawMessage) []map[string]any {
	var sug []map[string]any
	json.Unmarshal(suggestions, &sug)
	var out []map[string]any
	for _, s := range sug {
		if s["type"] == "setMode" {
			continue // allowing one request shouldn't change the permission mode
		}
		s["destination"] = "session"
		out = append(out, s)
	}
	if len(out) == 0 {
		out = []map[string]any{{"type": "addRules", "rules": []any{map[string]any{"toolName": tool}},
			"behavior": "allow", "destination": "session"}}
	}
	return out
}

// control sends a control request and waits for Claude's answer.
func (p *claudeProcess) control(req map[string]any) error {
	_, err := p.controlWait(req, 15*time.Second)
	return err
}

// controlResult is Claude's answer to a control request.
type controlResult struct {
	err      string
	response json.RawMessage
}

func (p *claudeProcess) controlWait(req map[string]any, timeout time.Duration) (json.RawMessage, error) {
	p.mu.Lock()
	p.seq++
	id := fmt.Sprintf("chit-%d", p.seq)
	ch := make(chan controlResult, 1)
	p.waiting[id] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiting, id)
		p.mu.Unlock()
	}()
	if err := p.write(map[string]any{"type": "control_request", "request_id": id, "request": req}); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if r.err != "" {
			return nil, errors.New(r.err)
		}
		return r.response, nil
	case <-p.done:
		return nil, errors.New("claude exited")
	case <-time.After(timeout):
		return nil, errors.New("claude didn't answer")
	}
}

// checkTools makes sure, as a turn starts, that chit's own tools (its MCP
// server, "chit") are connected. Claude Code gives the server 30 seconds to
// start, and on a machine under heavy load it can take longer: the session
// then runs without chit's tools, so the agent can't reply to anyone, nor say
// that it can't. Claude Code doesn't try again by itself; a reconnect brings
// the tools back in the same session, and the turn can use them at its next
// step.
func (p *claudeProcess) checkTools() {
	p.mu.Lock()
	if p.checking {
		p.mu.Unlock()
		return
	}
	p.checking = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.checking = false
		p.mu.Unlock()
	}()
	status, why := p.toolsStatus()
	// Still starting: wait for it to connect or give up, as Claude Code
	// does after 30 seconds.
	for deadline := time.Now().Add(2 * time.Minute); status == "pending" && time.Now().Before(deadline); {
		select {
		case <-p.done:
			return
		case <-time.After(toolsPoll):
		}
		status, why = p.toolsStatus()
	}
	switch status {
	case "", "connected", "pending", "disabled":
		return // fine, or nothing to do about it (an older Claude Code doesn't say)
	}
	log.Printf("chit's tools %s in a Claude session (%s); reconnecting them", status, why)
	if _, err := p.controlWait(map[string]any{"subtype": "mcp_reconnect", "serverName": "chit"}, 2*time.Minute); err != nil {
		why = err.Error()
	}
	if status, again := p.toolsStatus(); status == "connected" {
		log.Printf("chit's tools are back")
		return
	} else if again != "" {
		why = again
	}
	p.ev.Output("error", "chit's tools didn't connect ("+why+"), nor when chit tried again, so the agent can't message anyone or post this turn. "+
		"chit tries again when its next turn starts; Restart on its machine's page restarts it.")
}

// toolsPoll is how often checkTools asks again while chit's tools start.
var toolsPoll = 2 * time.Second

// toolsStatus asks Claude Code how chit's tools server is: pending,
// connected, failed and so on, and why it failed. It's "" if Claude Code
// doesn't say.
func (p *claudeProcess) toolsStatus() (status, why string) {
	resp, err := p.controlWait(map[string]any{"subtype": "mcp_status"}, 15*time.Second)
	if err != nil {
		return "", ""
	}
	var r struct {
		Servers []struct {
			Name, Status, Error string
			Code                string `json:"error_code"`
		} `json:"mcpServers"`
	}
	json.Unmarshal(resp, &r)
	for _, s := range r.Servers {
		if s.Name == "chit" {
			return s.Status, cmp.Or(truncate(s.Error, 200), s.Code, s.Status)
		}
	}
	return "", ""
}

// Interrupt ends the turn under way. Messages steered into it that Claude
// hasn't taken in yet are withdrawn (cancel_queued), rather than starting a
// turn of their own once this one stops; they wait for the next turn.
func (p *claudeProcess) Interrupt() error {
	p.mu.Lock()
	p.interrupt = true
	p.mu.Unlock()
	resp, err := p.controlWait(map[string]any{"subtype": "interrupt", "cancel_queued": true}, 15*time.Second)
	if err != nil {
		return err
	}
	var r struct{ Cancelled []string }
	json.Unmarshal(resp, &r)
	for _, uuid := range r.Cancelled {
		p.steerDone(uuid, true)
	}
	return nil
}

func (p *claudeProcess) SetLive(key, value string) error {
	switch key {
	case "effort":
		if value == "" {
			// Back to the default, which only a new process is sure to have.
			return errors.New("clearing the effort needs a restart")
		}
		return p.control(map[string]any{"subtype": "apply_flag_settings", "settings": map[string]any{"effortLevel": value}})
	case "model":
		req := map[string]any{"subtype": "set_model"}
		if value != "" {
			req["model"] = value
		}
		return p.control(req)
	case "permission_mode":
		return p.control(map[string]any{"subtype": "set_permission_mode", "mode": cmp.Or(value, "default")})
	}
	return fmt.Errorf("%s can't change while claude runs", key)
}

func (p *claudeProcess) Answer(id string, a Answer) error {
	p.mu.Lock()
	req, ok := p.approvals[id]
	delete(p.approvals, id)
	session := p.session
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("no pending approval %s", id)
	}
	note := strings.TrimSpace(a.Note)
	decision := map[string]any{"behavior": "deny", "message": "The human denied this."}
	if note != "" {
		decision["message"] = "The human denied this, and said:\n" + note
	}
	switch {
	case req.tool == "AskUserQuestion" && a.Allow:
		// Claude reads the answers by each question's text; several are
		// joined with commas.
		var in map[string]any
		json.Unmarshal(req.input, &in)
		if in == nil {
			in = map[string]any{}
		}
		answers := map[string]string{}
		for q, as := range a.Answers {
			answers[q] = strings.Join(as, ", ")
		}
		in["answers"] = answers
		decision = map[string]any{"behavior": "allow", "updatedInput": in}
	case req.tool == "AskUserQuestion":
		decision["message"] = "The human didn't answer your questions."
		if note != "" {
			decision["message"] = "The human didn't answer your questions, and said:\n" + note
		}
	case req.tool == "ExitPlanMode" && a.Allow:
		// Approving the plan leaves plan mode, for the mode the human chose.
		decision = map[string]any{"behavior": "allow", "updatedInput": req.input, "updatedPermissions": []any{
			map[string]any{"type": "setMode", "mode": cmp.Or(a.Mode, "default"), "destination": "session"}}}
	case req.tool == "ExitPlanMode":
		decision["message"] = "The human wants you to keep planning."
		if note != "" {
			decision["message"] = "The human wants you to keep planning, and said:\n" + note
		}
	case a.Allow:
		decision = map[string]any{"behavior": "allow", "updatedInput": req.input}
		if a.Session {
			decision["updatedPermissions"] = sessionPermissions(req.tool, req.suggestions)
		}
	}
	if err := p.write(controlResponse(id, decision, "")); err != nil {
		return err
	}
	// A decision has no place for a note but a denial's message: a note with
	// an answer, an allowed tool or an approved plan follows it, as a message
	// Claude reads next.
	if note != "" && a.Allow {
		said := map[string]string{"AskUserQuestion": "With their answers, the human said:", "ExitPlanMode": "The human approved your plan, and said:"}[req.tool]
		p.write(map[string]any{
			"type":               "user",
			"message":            map[string]any{"role": "user", "content": "[chit] " + cmp.Or(said, "The human allowed that, and said:") + "\n" + note},
			"parent_tool_use_id": nil,
			"priority":           "next",
			"uuid":               newUUID(),
		})
	}
	p.mu.Lock()
	status := p.restingStatus()
	p.mu.Unlock()
	p.ev.Status(status, session)
	return nil
}

// restingStatus is the agent's status when nothing is waiting for the human:
// working during a turn; between turns, background while background tasks
// (shell commands, subagents) still run, and idle once they're done. Claude
// Code starts a turn by itself when a background task finishes. Call it with
// p.mu held.
func (p *claudeProcess) restingStatus() string {
	switch {
	case p.inTurn:
		return "working"
	case p.tasks > 0:
		return "background"
	}
	return "idle"
}

func controlResponse(id string, response any, errText string) map[string]any {
	if errText != "" {
		return map[string]any{"type": "control_response",
			"response": map[string]any{"subtype": "error", "request_id": id, "error": errText}}
	}
	return map[string]any{"type": "control_response",
		"response": map[string]any{"subtype": "success", "request_id": id, "response": response}}
}

func (p *claudeProcess) Stop() {
	p.wmu.Lock()
	p.stdin.Close()
	p.wmu.Unlock()
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		p.cmd.Process.Kill()
		<-p.done
	}
}

// claudeEvent is the part of a stream-json line that chit reads.
type claudeEvent struct {
	Type            string `json:"type"`
	Subtype         string `json:"subtype"`
	Model           string `json:"model"` // in system init: the full name of the model
	SessionID       string `json:"session_id"`
	IsError         bool   `json:"is_error"`
	Result          string `json:"result"`
	ParentToolUseID string `json:"parent_tool_use_id"` // set on a subagent's messages
	Message         struct {
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Name      string          `json:"name"`
			ID        string          `json:"id"`          // of a tool use
			ToolUseID string          `json:"tool_use_id"` // of a tool result
			Input     json.RawMessage `json:"input"`
			Content   json.RawMessage `json:"content"` // of a tool result
		} `json:"content"`
	} `json:"message"`
	CommandUUID string `json:"command_uuid"` // in command_lifecycle: a message's uuid
	State       string `json:"state"`        // in command_lifecycle: queued, started, completed, cancelled…
	// In task_started, task_progress, task_updated and task_notification.
	TaskID          string          `json:"task_id"`
	TaskType        string          `json:"task_type"`
	Description     string          `json:"description"`
	IsBackgrounded  bool            `json:"is_backgrounded"`
	OwnedBySubagent bool            `json:"owned_by_subagent"`
	LastToolName    string          `json:"last_tool_name"`
	Status          string          `json:"status"`
	Summary         string          `json:"summary"`
	Patch           json.RawMessage `json:"patch"`
	// In api_retry: Claude Code retries a request that failed.
	Attempt     int               `json:"attempt"`
	MaxRetries  int               `json:"max_retries"`
	ErrorStatus int               `json:"error_status"`
	ErrorName   string            `json:"error"`
	Tasks       []json.RawMessage `json:"tasks"` // in background_tasks_changed
	RequestID   string            `json:"request_id"`
	Request     struct {
		Subtype     string          `json:"subtype"`
		ToolName    string          `json:"tool_name"`
		Input       json.RawMessage `json:"input"`
		Suggestions json.RawMessage `json:"permission_suggestions"`
	} `json:"request"`
	Response struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
		Response  struct {
			Model string `json:"model"` // in the answer to set_model
		} `json:"response"`
	} `json:"response"`
}

func (p *claudeProcess) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			p.handle(line)
		}
		if err != nil {
			return
		}
	}
}

func (p *claudeProcess) handle(line []byte) {
	var e claudeEvent
	if json.Unmarshal(line, &e) != nil {
		return
	}
	// The model's full name comes at the start of each turn, and in the answer
	// to a live switch; not from replies, which may be a subagent's.
	model := ""
	switch {
	case e.Type == "system" && e.Subtype == "init":
		model = e.Model
	case e.Type == "control_response":
		model = e.Response.Response.Model
	}
	if model != "" {
		p.mu.Lock()
		changed := model != p.model
		p.model = model
		p.mu.Unlock()
		if changed {
			p.ev.Model(model)
		}
	}
	p.mu.Lock()
	if e.SessionID != "" {
		p.session = e.SessionID
	}
	session := p.session
	p.mu.Unlock()

	switch e.Type {
	case "system":
		switch e.Subtype {
		case "init":
			p.mu.Lock()
			p.inTurn = true
			// Tasks that ended before this turn are done with.
			var running []Task
			for _, t := range p.liveTasks {
				if t.Status == "running" {
					running = append(running, t)
				}
			}
			dropped := len(running) != len(p.liveTasks)
			p.liveTasks = running
			p.mu.Unlock()
			p.ev.Status("working", session)
			go p.checkTools()
			if dropped {
				p.sendLive()
			}
		case "task_started", "task_progress", "task_updated", "task_notification":
			p.taskEvent(e)
		case "api_retry":
			// Said once, on the second attempt: a single retry is routine.
			if e.Attempt == 2 {
				why := cmp.Or(e.ErrorName, "an error")
				switch e.ErrorStatus {
				case 529:
					why = "overloaded"
				case 429:
					why = "rate limited"
				}
				if e.ErrorStatus != 0 {
					why = fmt.Sprintf("%s, %d", why, e.ErrorStatus)
				}
				p.ev.Notice("retry", fmt.Sprintf("Claude's API is failing (%s); Claude Code keeps retrying, up to %d times.", why, e.MaxRetries), 0)
			}
		case "background_tasks_changed":
			p.mu.Lock()
			p.tasks = len(e.Tasks)
			status := p.restingStatus()
			p.mu.Unlock()
			if status != "working" {
				p.ev.Status(status, session)
			}
		}
	case "assistant":
		for _, b := range e.Message.Content {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) != "" {
					p.ev.Output("text", b.Text)
				}
			case "tool_use":
				// A foreground subagent is recorded before it's reported, so a
				// steer that follows the report finds it.
				if e.ParentToolUseID == "" && (b.Name == "Agent" || b.Name == "Task") {
					var in struct {
						Background bool `json:"run_in_background"`
					}
					json.Unmarshal(b.Input, &in)
					if !in.Background {
						p.mu.Lock()
						p.foreground[b.ID] = true
						p.mu.Unlock()
					}
				}
				if e.ParentToolUseID == "" && p.todoTool(b.Name, b.ID, b.Input) {
					p.sendLive()
				}
				p.ev.Output("tool", toolSummary(b.Name, b.Input))
			}
		}
	case "user":
		// A tool's result: a foreground subagent that returns is done, and a
		// todo created is numbered.
		for _, b := range e.Message.Content {
			if b.Type == "tool_result" {
				p.mu.Lock()
				delete(p.foreground, b.ToolUseID)
				p.mu.Unlock()
				if p.todoResult(b.ToolUseID, toolResultText(b.Content)) {
					p.sendLive()
				}
			}
		}
	case "rate_limit_event":
		p.rateLimits(line)
	case "command_lifecycle":
		// What became of a message we sent: taken into a turn, or dropped.
		switch e.State {
		case "started", "completed":
			p.steerDone(e.CommandUUID, false)
		case "cancelled", "discarded", "refused":
			p.steerDone(e.CommandUUID, true)
		}
	case "control_request":
		if e.Request.Subtype != "can_use_tool" {
			p.write(controlResponse(e.RequestID, nil, "chit doesn't handle "+e.Request.Subtype))
			return
		}
		p.mu.Lock()
		p.approvals[e.RequestID] = claudeRequest{tool: e.Request.ToolName, input: e.Request.Input, suggestions: e.Request.Suggestions}
		p.mu.Unlock()
		p.ev.Approval(approvalFor(e.RequestID, e.Request.ToolName, e.Request.Input))
		p.ev.Status("approval", session)
	case "control_response":
		p.mu.Lock()
		ch := p.waiting[e.Response.RequestID]
		p.mu.Unlock()
		if ch != nil {
			if e.Response.Subtype == "error" {
				ch <- controlResult{err: cmp.Or(e.Response.Error, "failed")}
			} else {
				var r struct {
					Response struct {
						Response json.RawMessage `json:"response"`
					} `json:"response"`
				}
				json.Unmarshal(line, &r)
				ch <- controlResult{response: r.Response.Response}
			}
		}
	case "result":
		p.mu.Lock()
		interrupted := p.interrupt
		p.interrupt = false
		blocked := p.blocked
		p.mu.Unlock()
		switch {
		case interrupted:
			p.ev.Output("error", "Interrupted.")
		case (e.IsError || e.Subtype != "success") && blocked != nil:
			// A usage limit, not a fault: say until when.
			p.ev.Notice("limit", fmt.Sprintf("Claude's %s usage limit is reached.", blocked.Name), blocked.ResetsAt)
		case e.IsError || e.Subtype != "success":
			p.ev.Output("error", cmp.Or(e.Result, strings.ReplaceAll(e.Subtype, "_", " ")))
		}
		go p.fetchContext()
		p.mu.Lock()
		p.inTurn = false
		p.foreground = map[string]bool{}
		status := p.restingStatus()
		p.mu.Unlock()
		p.ev.Status(status, session)
	}
}

// toolResultText is a tool result's text: a string, or text blocks.
func toolResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct{ Type, Text string }
	json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, x := range blocks {
		b.WriteString(x.Text)
	}
	return b.String()
}

// toolSummary describes a tool call on one line.
func toolSummary(name string, input json.RawMessage) string {
	var in map[string]any
	json.Unmarshal(input, &in)
	for _, key := range []string{"command", "file_path", "path", "pattern", "url", "query", "description"} {
		if v, ok := in[key].(string); ok && v != "" {
			return name + ": " + truncate(strings.Join(strings.Fields(v), " "), 200)
		}
	}
	return name + " " + truncate(string(input), 200)
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// ---------- reading saved sessions ----------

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

func claudeSessions(dir string, n int) ([]SessionInfo, int) {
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
	sessions := []SessionInfo{}
	for _, f := range files[:min(n, len(files))] {
		if s, err := readClaudeSession(f.path); err == nil {
			sessions = append(sessions, s)
		}
	}
	return sessions, len(files)
}

// claudeEntry is the part of a transcript line that chit reads.
type claudeEntry struct {
	Type        string `json:"type"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"` // set with /rename
	Message     struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

const (
	transcriptTail = 256 << 10 // read for a session's title and last messages
	recentMessages = 3
)

// readClaudeSession reads a session's title and last few messages from near
// the end of its transcript; transcripts can be large, so it reads no more.
func readClaudeSession(path string) (SessionInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return SessionInfo{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return SessionInfo{}, err
	}
	s := SessionInfo{ID: strings.TrimSuffix(filepath.Base(path), ".jsonl"), Modified: info.ModTime(), Recent: []string{}}
	start := max(0, info.Size()-transcriptTail)
	tail := make([]byte, info.Size()-start)
	n, _ := f.ReadAt(tail, start)
	var aiTitle, customTitle string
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
					// A batch that chit delivered, rather than something typed.
					if from, rest, ok := chitDelivery(text); ok {
						who, text = from+" via chit", truncate(rest, 120)
					}
				}
				s.Recent = append(s.Recent, who+": "+text)
			}
		}
	}
	s.Title = cmp.Or(customTitle, aiTitle)
	// The last few messages, starting with the last prompt if it's too far back.
	if keep := len(s.Recent) - recentMessages; lastPrompt >= 0 && lastPrompt < keep {
		s.Recent = append([]string{s.Recent[lastPrompt]}, s.Recent[keep+1:]...)
	} else {
		s.Recent = s.Recent[max(0, keep):]
	}
	return s, nil
}

// chitBatch matches the start of the messages that chit delivers to an agent,
// capturing the first sender.
var chitBatch = regexp.MustCompile(`^\[chit\] (?:A new message|\d+ new messages): — (?:direct message from (\S+)|#\S+, posted by (\S+))[^:]*: `)

// chitDelivery reports whether text, with its whitespace collapsed, starts
// like a batch of messages that chit delivered, and if so returns the first
// sender and the rest of the text.
func chitDelivery(text string) (from, rest string, ok bool) {
	m := chitBatch.FindStringSubmatch(text)
	if m == nil {
		return "", "", false
	}
	return cmp.Or(m[1], m[2]), text[len(m[0]):], true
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
// that Claude Code wrapped in tags, such as a slash command or a chit batch.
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
	if strings.HasPrefix(text, "[chit]") {
		return truncate(text, 400) // shortened again once the header is gone
	}
	return truncate(text, 120)
}

// truncate shortens s to at most n characters, ending it with an ellipsis if it
// was longer.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// envWithout returns env without the variables whose names start with prefix.
func envWithout(env []string, prefix string) []string {
	var out []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}

// ProbeLimits finds the account Claude Code is signed in to on this machine,
// and its usage limits: it starts claude headless and asks (initialize, then
// get_usage), sending no prompt, so it costs nothing.
func (claudeRuntime) ProbeLimits(ctx context.Context) (AccountLimits, error) {
	out := AccountLimits{Runtime: "claude"}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claudeCommand(), "-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--no-session-persistence", "--strict-mcp-config")
	cmd.Dir = os.TempDir()
	cmd.Env = envWithout(os.Environ(), "CHIT_")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return out, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return out, err
	}
	if err := cmd.Start(); err != nil {
		return out, err
	}
	defer func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
	}()
	fmt.Fprintln(stdin, `{"type":"control_request","request_id":"chit-account","request":{"subtype":"initialize"}}`)
	fmt.Fprintln(stdin, `{"type":"control_request","request_id":"chit-usage","request":{"subtype":"get_usage"}}`)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(nil, 16<<20)
	got := 0
	for got < 2 && sc.Scan() {
		var msg struct {
			Type     string
			Response struct {
				Subtype   string
				RequestID string          `json:"request_id"`
				Response  json.RawMessage `json:"response"`
			}
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.Type != "control_response" {
			continue
		}
		switch msg.Response.RequestID {
		case "chit-account":
			got++
			var r struct {
				Account struct {
					Email            string
					SubscriptionType string `json:"subscriptionType"`
				}
			}
			json.Unmarshal(msg.Response.Response, &r)
			out.Account, out.Plan = r.Account.Email, r.Account.SubscriptionType
		case "chit-usage":
			got++
			out.Limits = claudeUsageLimits(msg.Response.Response)
		}
	}
	if got < 2 {
		return out, errors.New("claude didn't answer")
	}
	return out, nil
}

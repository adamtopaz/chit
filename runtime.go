package main

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// A Runtime is a coding agent that chit host can run, such as Claude Code.
// Adding a runtime means implementing this interface and listing it in
// runtimes.
type Runtime interface {
	Name() string  // as the hub and the web app know it, such as "claude"
	Title() string // for people, such as "Claude Code"
	// Version returns the installed version, or "" if the runtime isn't
	// installed on this machine.
	Version() string
	// Settings lists what the web app can configure for an agent.
	Settings() []Setting
	// Sessions returns the n most recent saved sessions started in dir, and
	// how many there are.
	Sessions(dir string, n int) ([]SessionInfo, int)
	// Start runs an agent: a new session, or spec.SessionID resumed. It reports
	// what happens to ev until the process ends.
	Start(spec AgentSpec, ev Events) (Process, error)
}

// ModelForgetter is a runtime that caches what it says about its models, for
// its settings; ForgetModels drops that, to ask again, as after an upgrade.
type ModelForgetter interface {
	ForgetModels()
}

var runtimes = map[string]Runtime{
	"claude": claudeRuntime{},
	"codex":  codexRuntime{},
}

func runtimeNames() string {
	var names []string
	for n := range runtimes {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// A Setting is one option of an agent that the web app shows as a form field.
type Setting struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Type    string   `json:"type"` // select, text or textarea
	Options []string `json:"options,omitempty"`
	Custom  bool     `json:"custom,omitempty"` // a select that also takes other values
	Help    string   `json:"help,omitempty"`
	// Live settings change on a running agent; the others restart it, between
	// turns, in the same session.
	Live bool `json:"live,omitempty"`
}

// A SessionInfo describes a saved session, for choosing one to resume.
type SessionInfo struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Modified time.Time `json:"modified"`
	Recent   []string  `json:"recent"` // the last few messages, one line each
}

// AgentSpec is what a runtime needs to start an agent.
type AgentSpec struct {
	ID, Name     string
	Dir          string // absolute
	SessionID    string // "" for a new session
	Instructions string // chit's, added to the system prompt
	Settings     map[string]string
	MCPConfig    string // path of an MCP configuration that gives the agent chit's tools
	AttachDir    string // the folder of the human's attachments for the agent, which it may read
}

// Events receives what happens in a running agent.
type Events interface {
	// Status reports idle, working or approval, and the session ID once known.
	Status(status, sessionID string)
	// Output reports text the agent wrote ("text"), a tool it used ("tool"),
	// or a problem ("error").
	Output(kind, text string)
	// Approval asks the human something: whether the agent may use a tool,
	// a question, or whether its plan is good.
	Approval(r ApprovalRequest)
	// Model reports the model the agent runs, by its full name, such as
	// claude-opus-5-5, which settings may name by an alias, such as opus.
	Model(name string)
	// Undelivered reports a message given to Steer that the agent didn't take
	// in after all: its turn was interrupted first. It's to wait for the next.
	Undelivered(tag string)
	// Usage reports how full the agent's context is, or its account's usage
	// limits, whichever it has news of.
	Usage(u Usage)
	// Live reports what the agent is doing beside its replies, whole, when it
	// changes: its todo list, and its tasks (background commands, subagents).
	Live(l Live)
	// Notice tells the human something that isn't an error: a usage limit
	// reached (until when, in Unix seconds), or the provider's API failing
	// for a while ("limit" or "retry").
	Notice(kind, text string, until int64)
}

// AccountLimits is the account a runtime is signed in to on this machine, and
// its usage limits.
type AccountLimits struct {
	Runtime string  `json:"runtime"`
	Account string  `json:"account,omitempty"` // its email
	Plan    string  `json:"plan,omitempty"`
	Limits  []Limit `json:"limits"`
}

// A LimitsProber is a Runtime that can look up its account's usage limits
// without an agent running.
type LimitsProber interface {
	ProbeLimits(ctx context.Context) (AccountLimits, error)
}

// Live is what an agent is doing beside its replies.
type Live struct {
	Todos []Todo `json:"todos"`
	Tasks []Task `json:"tasks"`
}

// Todo is an item of the agent's own todo list.
type Todo struct {
	Text   string `json:"text"`
	Status string `json:"status"` // pending, in_progress or completed
}

// Task is work beside the agent's turn: a command in the background, or a
// subagent.
type Task struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // shell, agent or other
	Description string `json:"description"`
	Background  bool   `json:"background"`
	Status      string `json:"status"`             // running, completed, failed or stopped
	Progress    string `json:"progress,omitempty"` // what it's doing now
	Summary     string `json:"summary,omitempty"`  // how it ended
	Started     int64  `json:"started"`            // Unix ms
	Ended       int64  `json:"ended,omitempty"`
}

// Usage is what an agent reports of its context and its account's limits.
type Usage struct {
	Context *ContextUsage `json:"context,omitempty"`
	Limits  []Limit       `json:"limits,omitempty"`
}

// ContextUsage is how many tokens the conversation takes of the model's
// context window.
type ContextUsage struct {
	Used int64 `json:"used"`
	Max  int64 `json:"max"`
}

// Limit is one of the account's usage limits, such as its 5-hour window.
type Limit struct {
	Name        string  `json:"name"` // 5-hour, Weekly, Weekly (Opus)…
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    int64   `json:"resets_at,omitempty"` // Unix seconds
	Blocked     bool    `json:"blocked,omitempty"`   // reached: requests wait until it resets
}

// errNoTurn is Steer's answer when there's no turn to steer.
var errNoTurn = errors.New("no turn under way")

// ApprovalRequest is something an agent waits for the human to decide.
type ApprovalRequest struct {
	ID    string
	Tool  string          // the tool it wants to use
	Input json.RawMessage // the tool's input
	// Kind is "tool" (may it use the tool?), "question" (it asks the human
	// Questions) or "plan" (is its Plan good, and may it go ahead?).
	Kind      string
	Session   bool // the human may allow it for the rest of the session
	Questions []Question
	Plan      string // Markdown
	// Async questions don't hold the agent up: it asked and went on, and the
	// answers reach it as a message from the human, which the hub sends.
	Async bool
}

// Question is one question an agent asks. The answer to it is one or more of
// its options' labels, or, if Other, text of the human's own.
type Question struct {
	ID       string   `json:"id"`
	Header   string   `json:"header,omitempty"`
	Question string   `json:"question"`
	Options  []Option `json:"options,omitempty"`
	Multi    bool     `json:"multi,omitempty"`  // several options may be chosen
	Other    bool     `json:"other,omitempty"`  // the human may write their own answer
	Secret   bool     `json:"secret,omitempty"` // the answer is a secret, such as a password
}

type Option struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Answer is the human's decision on an ApprovalRequest.
type Answer struct {
	Allow   bool
	Note    string              // why, when denying, or the human's feedback
	Session bool                // allow it for the rest of the session
	Answers map[string][]string // a question's ID -> its answer
	Mode    string              // for a plan: the permission mode to carry it out in
}

// A Process is a running agent.
type Process interface {
	// Send gives the agent a user message, with images (paths of files) it's
	// to see; the runtime queues it during a turn.
	Send(text string, images []string) error
	// Steer gives a user message to the turn under way, or fails with
	// errNoTurn. If the turn ends without taking it in, the runtime reports
	// Undelivered(tag).
	Steer(text, tag string, images []string) error
	Interrupt() error // ends the current turn
	SetLive(key, value string) error
	Answer(approvalID string, a Answer) error
	Stop()                 // ends the process, waiting a little for it to finish
	Done() <-chan struct{} // closed when the process has ended
	Err() string           // why it ended, if it failed
}

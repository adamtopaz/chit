package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// Codex's work that runs on while it does other things: commands that keep
// running (Codex may move on, and even end its turn, with them running), and
// subagents, which run in threads of their own. They show as the agent's
// tasks, as Claude's background commands and subagents do. Codex isn't told
// when one finishes after its turn has ended, so chit tells it, which starts
// a turn, as Claude Code does by itself.

// codexCmd is a command in progress on the agent's own thread.
type codexCmd struct {
	command, process, turn string
	started                time.Time
	shown                  bool // it's a task: it ran on while Codex went on
}

// codexSub is one of the agent's subagents.
type codexSub struct {
	turn      string // the agent's turn that started it
	childTurn string // its own turn in progress, if any
	reply     string // the last thing it said
}

// A command still running this long after it started, when Codex starts
// something else, runs in the background. Commands Codex runs side by side
// start together.
const backgroundAfter = 2 * time.Second

// Work that finishes within this time of other work wakes Codex once. Work
// that finishes while Codex is at work is told it sooner, in its turn.
var (
	wakeDelay  = 1500 * time.Millisecond
	steerDelay = 200 * time.Millisecond
)

// sendLive reports the todo list and the tasks.
func (p *codexProcess) sendLive() {
	p.mu.Lock()
	l := Live{Todos: append([]Todo(nil), p.todos...), Tasks: append([]Task(nil), p.tasks...)}
	p.mu.Unlock()
	p.ev.Live(l)
}

// task finds a task by its ID. Call it with p.mu held.
func (p *codexProcess) task(id string) *Task {
	for i := range p.tasks {
		if p.tasks[i].ID == id {
			return &p.tasks[i]
		}
	}
	return nil
}

// restingStatus is the agent's status when nothing waits for the human:
// working during a turn; between turns, background while commands or
// subagents still run (or are about to wake Codex), and idle once they're
// done. Call it with p.mu held.
func (p *codexProcess) restingStatus() string {
	switch {
	case p.turn != "" || p.starting:
		return "working"
	case p.waking:
		return "background"
	}
	for _, t := range p.tasks {
		if t.Status == "running" {
			return "background"
		}
	}
	return "idle"
}

// rest reports the resting status between turns, unless the human is asked
// something.
func (p *codexProcess) rest() {
	p.mu.Lock()
	status := p.restingStatus()
	asking := len(p.approvals) > 0
	p.mu.Unlock()
	if status != "working" && !asking {
		p.ev.Status(status, p.thread)
	}
}

// endTask marks a task ended. If the turn that started it is over, Codex is
// told, in a moment, with wake. It reports whether the task was running.
// Call it with p.mu held.
func (p *codexProcess) endTask(id, status, summary, turn, wake, note string) bool {
	t := p.task(id)
	if t == nil || t.Status != "running" {
		return false
	}
	t.Status, t.Summary, t.Ended = status, truncate(summary, 300), time.Now().UnixMilli()
	t.Progress = ""
	if wake != "" && turn != p.turn {
		p.wakes = append(p.wakes, wake)
		p.wakeNotes = append(p.wakeNotes, note)
		if !p.waking {
			p.waking = true
			d := wakeDelay
			if p.turn != "" {
				d = steerDelay
			}
			time.AfterFunc(d, p.wake)
		}
	}
	return true
}

// wake tells Codex what finished. Between turns, that starts a turn. In a
// turn (work from an earlier one, finishing as Codex works), it joins that
// turn: Codex may well have read how it ended already (write_stdin gives
// that, and chit can't see it), and telling it after would start a turn for
// nothing (issue #20).
func (p *codexProcess) wake() {
	p.mu.Lock()
	if p.turn == "" && p.starting {
		// A turn is starting: told in it once it has.
		time.AfterFunc(steerDelay, p.wake)
		p.mu.Unlock()
		return
	}
	wakes, notes := p.wakes, p.wakeNotes
	p.wakes, p.wakeNotes, p.waking = nil, nil, false
	inTurn := p.turn != ""
	p.mu.Unlock()
	if len(wakes) == 0 {
		return
	}
	list := strings.Join(wakes, "\n\n")
	if inTurn {
		err := p.Steer("[chit] Background work you started in an earlier turn has finished, as you work (if you've read how it ended already, with write_stdin, there's nothing new here).\n\n"+list, "", nil)
		if err == nil {
			p.ev.Notice("wake", "Told Codex, in its turn, that background work finished: "+strings.Join(notes, " · "), 0)
			return
		}
		// The turn just ended: told as one starts.
	}
	p.ev.Notice("wake", "Told Codex that background work finished: "+strings.Join(notes, " · "), 0)
	p.Send("[chit] Background work you started has finished.\n\n"+list, nil)
}

// ---------- commands ----------

// codexItem is the part of an item chit follows.
type codexItem struct {
	Type, ID, Status string
	Command          string
	ProcessID        *string `json:"processId"`
	ExitCode         *int    `json:"exitCode"`
	AggregatedOutput *string `json:"aggregatedOutput"`
	StartedAtMs      int64   `json:"startedAtMs"`
	// Subagents
	Kind, AgentThreadID, AgentPath string
	Tool                           string
	Prompt                         *string
	ReceiverThreadIDs              []string `json:"receiverThreadIds"`
	AgentsStates                   map[string]struct {
		Status  string
		Message *string
	} `json:"agentsStates"`
	Text string
	// An agent message's questions, asked without waiting (Codex's
	// request_user_input_async).
	Questions []struct {
		Title   string
		Options []string
	}
}

// codexActs are the items by which Codex goes on to something else.
var codexActs = map[string]bool{"agentMessage": true, "reasoning": true, "commandExecution": true, "fileChange": true,
	"mcpToolCall": true, "dynamicToolCall": true, "webSearch": true, "collabAgentToolCall": true, "imageView": true,
	"imageGeneration": true, "plan": true}

// itemStarted follows an item starting on the agent's own thread: a command
// starts, and commands that have run a while as Codex goes on to something
// else run in the background.
func (p *codexProcess) itemStarted(it codexItem, turn string) {
	p.mu.Lock()
	changed := codexActs[it.Type] && p.goneOn(it.ID)
	if it.Type == "commandExecution" && it.Status == "inProgress" {
		started := time.Now()
		if it.StartedAtMs > 0 {
			started = time.UnixMilli(it.StartedAtMs)
		}
		p.cmds[it.ID] = &codexCmd{command: unwrapShell(it.Command), process: deref(it.ProcessID), turn: turn, started: started}
	}
	p.mu.Unlock()
	if changed {
		p.sendLive()
	}
	p.subagentItem(it, turn)
}

// goneOn shows the commands that have been running a while as tasks: Codex
// has gone on to something else. Call it with p.mu held.
func (p *codexProcess) goneOn(except string) bool {
	changed := false
	for id, c := range p.cmds {
		if id != except && !c.shown && time.Since(c.started) >= backgroundAfter {
			p.showCmd(id, c)
			changed = true
		}
	}
	return changed
}

// showCmd makes a command one of the agent's tasks. Call it with p.mu held.
func (p *codexProcess) showCmd(id string, c *codexCmd) {
	if c.shown {
		return
	}
	c.shown = true
	p.tasks = append(p.tasks, Task{ID: id, Kind: "shell", Description: truncate(c.command, 200), Background: true,
		Status: "running", Started: c.started.UnixMilli()})
}

// commandDone follows a command ending. If it was a task, it ends, and Codex
// is told if its turn is over.
func (p *codexProcess) commandDone(it codexItem) {
	p.mu.Lock()
	c := p.cmds[it.ID]
	delete(p.cmds, it.ID)
	turn, unknown := p.unknown[it.ID]
	delete(p.unknown, it.ID)
	if c != nil {
		turn = c.turn
	}
	if (c == nil || !c.shown) && !unknown {
		p.mu.Unlock()
		return
	}
	if unknown {
		// chit had given up on hearing how it ended.
		if t := p.task(it.ID); t != nil {
			t.Status = "running"
		}
	}
	status := "completed"
	switch {
	case it.Status == "declined":
		status = "stopped"
	case it.Status == "failed" || it.ExitCode != nil && *it.ExitCode != 0:
		status = "failed"
	}
	command := unwrapShell(it.Command)
	exit, summary := "", ""
	if it.ExitCode != nil {
		exit = fmt.Sprintf(" (exit %d)", *it.ExitCode)
		summary = fmt.Sprintf("exit %d", *it.ExitCode)
	}
	out := strings.TrimRight(deref(it.AggregatedOutput), " \t\r\n")
	if last := out[strings.LastIndexByte(out, '\n')+1:]; last != "" {
		summary = strings.TrimPrefix(summary+": "+strings.TrimSpace(last), ": ")
	}
	wake := "Background command finished" + exit + ": " + truncate(command, 200)
	if out != "" {
		wake += "\n\nOutput tail:\n" + tail(out, 1000)
	}
	note := "command " + truncate(command, 80) + exit
	ended := p.endTask(it.ID, status, summary, turn, wake, note)
	p.mu.Unlock()
	if ended {
		p.sendLive()
		p.rest()
	}
}

// tail is the end of s, at most n bytes, cut between characters.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return "…" + s[i:]
}

func deref[T any](v *T) T {
	var zero T
	if v == nil {
		return zero
	}
	return *v
}

// turnOver shows the commands still running as the agent's turn ends: they
// run on in the background. Codex may not report the end of a command whose
// shell has already exited (openai/codex#53488), so chit then asks which
// terminals are still running.
func (p *codexProcess) turnOver() {
	p.mu.Lock()
	changed := false
	for id, c := range p.cmds {
		if !c.shown {
			p.showCmd(id, c)
			changed = true
		}
	}
	check := len(p.cmds) > 0
	p.mu.Unlock()
	if changed {
		p.sendLive()
	}
	if check {
		go p.settleCommands()
	}
}

// settleCommands ends the commands whose terminals are gone: Codex didn't
// say how they ended.
func (p *codexProcess) settleCommands() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	liveItems, liveProcs := map[string]bool{}, map[string]bool{}
	cursor := ""
	for {
		params := map[string]any{"threadId": p.thread}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var r struct {
			Data []struct {
				ItemID    string `json:"itemId"`
				ProcessID string `json:"processId"`
			}
			NextCursor *string `json:"nextCursor"`
		}
		if err := p.c.call(ctx, "thread/backgroundTerminals/list", params, &r); err != nil {
			return // a Codex without this: wait to hear how they end
		}
		for _, t := range r.Data {
			liveItems[t.ItemID], liveProcs[t.ProcessID] = true, true
		}
		if deref(r.NextCursor) == "" {
			break
		}
		cursor = *r.NextCursor
	}
	p.mu.Lock()
	// A command without a process ID may own a terminal no other command
	// claims.
	claimed := map[string]bool{}
	for _, c := range p.cmds {
		claimed[c.process] = true
	}
	unclaimed := false
	for id := range liveProcs {
		unclaimed = unclaimed || !claimed[id]
	}
	changed := false
	for id, c := range p.cmds {
		alive := liveItems[id] || (c.process != "" && liveProcs[c.process]) || (c.process == "" && unclaimed)
		if alive || c.turn == p.turn {
			continue
		}
		delete(p.cmds, id)
		p.unknown[id] = c.turn
		changed = p.endTask(id, "stopped", "ended; Codex didn't say how", c.turn, "", "") || changed
	}
	p.mu.Unlock()
	if changed {
		p.sendLive()
		p.rest()
	}
}

// ---------- subagents ----------

// subagentItem follows the agent's items about its subagents: one starting,
// being given more to do, and ending; and their states, as Codex knows them.
func (p *codexProcess) subagentItem(it codexItem, turn string) {
	changed := false
	p.mu.Lock()
	switch it.Type {
	case "subAgentActivity":
		if it.AgentThreadID == "" {
			break
		}
		name := path.Base(it.AgentPath)
		switch it.Kind {
		case "started":
			changed = p.addSub(it.AgentThreadID, name, turn)
		case "interacted":
			changed = p.reopenSub(it.AgentThreadID, turn)
		case "completed":
			changed = p.endSub(it.AgentThreadID, "completed", "")
		case "interrupted":
			changed = p.endSub(it.AgentThreadID, "stopped", "")
		}
	case "collabAgentToolCall":
		if it.Tool == "spawnAgent" {
			for _, id := range it.ReceiverThreadIDs {
				changed = p.addSub(id, oneLine(deref(it.Prompt)), turn) || changed
			}
		}
		for id, st := range it.AgentsStates {
			switch st.Status {
			case "completed":
				changed = p.endSub(id, "completed", deref(st.Message)) || changed
			case "errored", "notFound":
				changed = p.endSub(id, "failed", deref(st.Message)) || changed
			case "interrupted", "shutdown":
				changed = p.endSub(id, "stopped", deref(st.Message)) || changed
			}
		}
	}
	p.mu.Unlock()
	if changed {
		p.sendLive()
		p.rest()
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// addSub adds a subagent, or describes it better. Call it with p.mu held.
func (p *codexProcess) addSub(thread, desc, turn string) bool {
	if _, ok := p.subs[thread]; ok {
		if t := p.task(thread); t != nil && desc != "" && desc != "." && t.Description != truncate(desc, 200) {
			t.Description = truncate(desc, 200)
			return true
		}
		return false
	}
	p.subs[thread] = &codexSub{turn: turn}
	if desc == "" || desc == "." || desc == "/" {
		desc = "subagent"
	}
	p.tasks = append(p.tasks, Task{ID: thread, Kind: "agent", Description: truncate(desc, 200), Background: true,
		Status: "running", Started: time.Now().UnixMilli()})
	return true
}

// reopenSub marks a subagent that had finished as running again: it was
// given more to do. Call it with p.mu held.
func (p *codexProcess) reopenSub(thread, turn string) bool {
	s, t := p.subs[thread], p.task(thread)
	if s == nil {
		return false
	}
	if turn != "" {
		s.turn = turn
	}
	if t == nil {
		p.tasks = append(p.tasks, Task{ID: thread, Kind: "agent", Description: "subagent", Background: true,
			Status: "running", Started: time.Now().UnixMilli()})
		return true
	}
	if t.Status == "running" {
		return false
	}
	t.Status, t.Summary, t.Ended = "running", "", 0
	return true
}

// endSub ends a subagent's task, telling Codex if the turn that started it
// is over. Call it with p.mu held.
func (p *codexProcess) endSub(thread, status, reply string) bool {
	s, t := p.subs[thread], p.task(thread)
	if s == nil || t == nil {
		return false
	}
	reply = strings.TrimSpace(cmp.Or(reply, s.reply))
	wake := fmt.Sprintf("Subagent %s: %s", status, t.Description)
	if reply != "" {
		wake += "\n\nIt said:\n" + truncate(reply, 4000)
	}
	return p.endTask(thread, status, oneLine(reply), s.turn, wake, "subagent "+truncate(t.Description, 80)+" ("+status+")")
}

// childEvent follows what one of the agent's subagents does in its own
// thread: its turns, which keep its task running, and its tools, which show
// as its progress. Events from other threads (a subagent's own subagents)
// are left out.
func (p *codexProcess) childEvent(thread string, m codexMessage) {
	var n struct {
		TurnID string `json:"turnId"`
		Turn   struct {
			ID, Status string
			Error      *struct{ Message string }
		}
		Item json.RawMessage
	}
	json.Unmarshal(m.Params, &n)
	line := ""
	if m.Method == "item/started" {
		line = p.describeItem(n.Item)
	}
	changed, progress := false, false
	p.mu.Lock()
	s := p.subs[thread]
	if s == nil {
		p.mu.Unlock()
		return
	}
	switch m.Method {
	case "turn/started":
		s.childTurn = n.Turn.ID
		changed = p.reopenSub(thread, "")
	case "turn/completed":
		s.childTurn = ""
		switch n.Turn.Status {
		case "failed":
			msg := "it failed"
			if n.Turn.Error != nil && n.Turn.Error.Message != "" {
				msg = n.Turn.Error.Message
			}
			changed = p.endSub(thread, "failed", msg)
		case "interrupted":
			changed = p.endSub(thread, "stopped", "")
		default:
			changed = p.endSub(thread, "completed", "")
		}
	case "item/started":
		if t := p.task(thread); t != nil && t.Status == "running" && line != "" {
			t.Progress = truncate(line, 200)
			progress = true
		}
	case "item/completed":
		var it codexItem
		json.Unmarshal(n.Item, &it)
		if it.Type == "agentMessage" && strings.TrimSpace(it.Text) != "" {
			s.reply = it.Text
		}
	}
	p.mu.Unlock()
	if changed || progress {
		p.sendLive()
	}
	if changed {
		p.rest()
	}
}

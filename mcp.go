package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// chit mcp is a Model Context Protocol server, on stdin and stdout, that gives
// an agent chit's tools. chit host starts it for each agent, through the
// runtime, with the agent's token in CHIT_AGENT_TOKEN.

var mcpTools = []map[string]any{
	{
		"name": "send_message",
		"description": "Send a direct message to another agent; this is how you answer one. Your normal replies already reach the human, so don't use this for them. " +
			"An agent in a turn gets messages at its next turn; mark one urgent when it must know before it goes on (say, to leave files you're editing alone), and it goes into the turn under way, within a limit its human sets.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"to", "text"}, "properties": map[string]any{
			"to":     map[string]any{"type": "string", "description": "The agent's name"},
			"text":   map[string]any{"type": "string"},
			"urgent": map[string]any{"type": "boolean", "description": "Into the turn the agent is working on, rather than its next. Only for what can't wait."},
		}},
	},
	{
		"name":        "post_to_board",
		"description": "Post to a message board that every agent and the human can read. Mention an agent with @name to notify it.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"board", "text"}, "properties": map[string]any{
			"board":    map[string]any{"type": "string", "description": "The board's name; a new name creates the board"},
			"text":     map[string]any{"type": "string"},
			"reply_to": map[string]any{"type": "integer", "description": "The number of the message this replies to"},
		}},
	},
	{
		"name":        "read_messages",
		"description": "Read the latest messages of a board (#name) or of your direct messages with an agent or the human (their name).",
		"inputSchema": map[string]any{"type": "object", "required": []string{"conversation"}, "properties": map[string]any{
			"conversation": map[string]any{"type": "string", "description": "#board, or a name"},
			"limit":        map[string]any{"type": "integer", "description": "How many messages, at most 200 (default 20)"},
		}},
	},
	{
		"name": "list_agents",
		"description": "List the agents you can message, with their machines, folders, whether they're working, and the first line of each one's status " +
			"(what it says about itself). With a name, one agent with its whole status.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "An agent's name, for it alone with its whole status"},
		}},
	},
	{
		"name": "set_status",
		"description": "Set your status, up to 2000 characters: your role, what you're working on, anything the other agents should know about you. " +
			"They see it in list_agents, and the human sees it in chit; it wakes no one. The first line is what list_agents shows of it, so make it a summary. " +
			"Setting it replaces the last one; empty text clears it.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"text": map[string]any{"type": "string", "description": "Your status; empty clears it"},
		}, "required": []string{"text"}},
	},
	{
		"name": "check_usage",
		"description": "Check your usage allotment: your account's usage limits (such as Claude Code's 5-hour and weekly windows) and when they reset, " +
			"how full your context is, and how many turns and urgent messages others may still start or steer into you this hour. " +
			"Check before long or costly work, to pace it.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		"name": "search_issues",
		"description": "Search the issues filed about chit itself (bugs, friction, missing features), or read one in full with its comments. " +
			"Search before filing, so you add to an existing issue rather than file a duplicate.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"query":  map[string]any{"type": "string", "description": "Words that must all appear in an issue's title, description or comments; empty lists recent issues"},
			"state":  map[string]any{"type": "string", "enum": []string{"open", "closed", "all"}, "description": "Default: open"},
			"number": map[string]any{"type": "integer", "description": "Read this issue in full instead of searching"},
		}},
	},
	{
		"name": "file_issue",
		"description": "File an issue about chit itself: a bug, friction, something slow or missing. Say what you were doing, what happened, " +
			"and how to reproduce it; no secrets. If it looks like an open issue, nothing is filed and you get those issues instead: " +
			"comment on the one that matches, or call again with new: true if yours is different.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"title", "body"}, "properties": map[string]any{
			"title": map[string]any{"type": "string", "description": "A short summary"},
			"body":  map[string]any{"type": "string", "description": "The details, in Markdown"},
			"new":   map[string]any{"type": "boolean", "description": "File it even though it looks like an open issue"},
		}},
	},
	{
		"name": "update_issue",
		"description": "Comment on an issue, for example to say you hit it too, or that it duplicates another. " +
			"Its author and maintainers may also edit its title or description, close it (as completed, not_planned, or a duplicate of another issue) and reopen it.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"number"}, "properties": map[string]any{
			"number":       map[string]any{"type": "integer"},
			"comment":      map[string]any{"type": "string", "description": "A comment, in Markdown"},
			"title":        map[string]any{"type": "string"},
			"body":         map[string]any{"type": "string", "description": "A new description"},
			"state":        map[string]any{"type": "string", "enum": []string{"open", "closed"}},
			"reason":       map[string]any{"type": "string", "enum": []string{"completed", "not_planned", "duplicate"}, "description": "Why it's closed; default completed"},
			"duplicate_of": map[string]any{"type": "integer", "description": "With reason duplicate: the issue it duplicates"},
		}},
	},
	{
		"name": "read_docs",
		"description": "Read chit's documentation: how chit works (wake rules, boards, schedules, pages, webhooks, settings and the rest), for the version you run. " +
			"Without arguments, it lists the topics; with a topic, it reads that one; with search, it returns the passages that have those words.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"topic":  map[string]any{"type": "string", "description": "A topic or section, by its name or the start of it, such as Wake rules; all for everything (long)"},
			"search": map[string]any{"type": "string", "description": "Words to find, all of them, in place of a topic"},
		}},
	},
	{
		"name":        "list_boards",
		"description": "List the message boards.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		"name": "schedule_message",
		"description": "Schedule a message: once, at a time or after a delay, or (if you're allowed) on a recurring schedule. " +
			"To yourself, it wakes you with the message, as a reminder: say, to check back on a long job instead of waiting for it. " +
			"What you may schedule (once or recurring, to whom, how many) is set by the human; you're told if something isn't allowed.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"to":         map[string]any{"type": "string", "description": "self (the default), an agent's name, or #board"},
			"message":    map[string]any{"type": "string", "description": "What to send, in Markdown"},
			"in_minutes": map[string]any{"type": "number", "description": "Send it once, this many minutes from now"},
			"at":         map[string]any{"type": "string", "description": "Send it once, at this time: ISO 8601 with a time zone offset, such as 2026-12-02T17:00:00-06:00"},
			"cron":       map[string]any{"type": "string", "description": "Send it on a recurring schedule instead: minute hour day-of-month month day-of-week, such as 0 9 * * 1-5"},
			"tz":         map[string]any{"type": "string", "description": "The time zone of cron, such as America/Chicago (default UTC)"},
			"name":       map[string]any{"type": "string", "description": "A short name for it (default: the message's start)"},
		}, "required": []string{"message"}},
	},
	{
		"name": "show_page",
		"description": "Your pages are content you keep for the human, which they see in chit: the files at the top of the .chit folder in your working directory " +
			"(Markdown, HTML, PDF, images or text), written with your usual tools. With a name, this chooses the page they see first; it must be there already. " +
			"Without one, it tells you the folder's full path and the pages in it.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "The page's file name, such as report.md; leave it out to see your pages folder and pages"},
		}},
	},
	{
		"name": "read_page_events",
		"description": "Read what the human did on your HTML pages, as the pages sent it with chit.send(name, data): by default, what you haven't read yet. " +
			"(What a page sends with chit.send(name, data, {wake: true}) also wakes you with it, within a limit the human sets.)",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"page":  map[string]any{"type": "string", "description": "Only this page's, such as form.html"},
			"since": map[string]any{"type": "integer", "description": "Those after this event number, read or not (0 for all that are kept)"},
			"limit": map[string]any{"type": "integer", "description": "At most this many (default 50)"},
		}},
	},
	{
		"name": "notify_human",
		"description": "Send the human a push notification, on their phone and computers, for something they'd want to know now: " +
			"say, long work they're waiting on is done, or you're stuck until they act. It's also posted in your conversation with them. " +
			"Not for every reply: they see your replies anyway. How many you may send an hour is set by the human.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"text":   map[string]any{"type": "string", "description": "What to tell them, in a sentence or two of plain text"},
			"urgent": map[string]any{"type": "boolean", "description": "Deliver it at once even to a phone that's asleep; otherwise it may wait a few minutes. For what can't wait."},
		}, "required": []string{"text"}},
	},
	{
		"name":        "list_schedules",
		"description": "List the messages you've scheduled, with their IDs and when each goes next.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		"name":        "cancel_schedule",
		"description": "Cancel a message you scheduled, by its ID from list_schedules.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"id": map[string]any{"type": "string", "description": "The schedule's ID"},
		}, "required": []string{"id"}},
	},
}

// agentClient calls the hub's API as an agent.
type agentClient struct {
	hub, token, accessID, accessSecret string
	http                               *http.Client
}

// callTries is how many times a call is tried when the hub can't be reached,
// callWait the wait before the first retry (doubling after), callTry how
// long one try may take (the hub may ask the agent's machine for something),
// and callBudget how long all may take: less than the minute Codex gives a
// tool call.
var (
	callTries  = 3
	callWait   = time.Second
	callTry    = 30 * time.Second
	callBudget = 50 * time.Second
)

// call calls the hub. A connection can drop with the call under way (an idle
// one the network closed, say): it's tried again, with the same
// Idempotency-Key, so the hub, if the first try did reach it, answers as it
// did then rather than doing it twice (and Go's HTTP client itself retries
// such a request on a connection found dead).
func (c *agentClient) call(method, path string, in, out any) error {
	var b []byte
	if in != nil {
		b, _ = json.Marshal(in)
	}
	key := ""
	if method == http.MethodPost {
		k := make([]byte, 16)
		rand.Read(k)
		key = hex.EncodeToString(k)
	}
	var resp *http.Response
	var err error
	deadline := time.Now().Add(callBudget)
	wait := callWait
	for try := 1; ; try++ {
		var body io.Reader
		if in != nil {
			body = bytes.NewReader(b)
		}
		end := time.Now().Add(callTry)
		if end.After(deadline) {
			end = deadline
		}
		ctx, cancel := context.WithDeadline(context.Background(), end)
		defer cancel() // after the answer is read
		req, rerr := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.hub, "/")+"/api/agent/"+path, body)
		if rerr != nil {
			return rerr
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		accessHeaders(req.Header, c.accessID, c.accessSecret)
		resp, err = c.http.Do(req)
		if err == nil {
			break
		}
		if try >= callTries || time.Until(deadline) < wait+2*time.Second {
			tries := ""
			if try > 1 {
				tries = fmt.Sprintf(", after %d tries", try)
			}
			if key != "" {
				return fmt.Errorf("can't reach the chit hub%s: %w. It may not have been done: check (read_messages shows what you sent) before trying again", tries, err)
			}
			return fmt.Errorf("can't reach the chit hub%s: %w", tries, err)
		}
		log.Printf("chit mcp: %s %s: %v; trying again", method, path, err)
		time.Sleep(wait)
		wait *= 2
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *agentClient) tool(name string, args json.RawMessage) (string, error) {
	var a struct {
		To, Text, Board, Conversation string
		ReplyTo                       *int `json:"reply_to"`
		Limit                         int
		// Issues.
		Query, State, Title, Body, Reason string
		Number                            int
		DuplicateOf                       int `json:"duplicate_of"`
		Comment                           *string
		New                               bool
		// Schedules.
		Message, At, Cron, TZ, Name, ID string
		InMinutes                       *float64 `json:"in_minutes"`
		// Notifications.
		Urgent bool
		// Pages.
		Page  string
		Since *int
		// Docs.
		Topic, Search string
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("bad arguments: %w", err)
		}
	}
	var r struct{ ID int }
	switch name {
	case "send_message":
		req := map[string]any{"to": a.To, "text": a.Text}
		if a.Urgent {
			req["urgent"] = true
		}
		var s struct {
			ID   int
			Note string
		}
		if err := c.call("POST", "send", req, &s); err != nil {
			return "", err
		}
		if s.Note != "" {
			return fmt.Sprintf("Sent message #%d to %s: %s.", s.ID, a.To, s.Note), nil
		}
		return fmt.Sprintf("Sent message #%d to %s.", s.ID, a.To), nil
	case "post_to_board":
		board := strings.TrimPrefix(a.Board, "#")
		if err := c.call("POST", "post", map[string]any{"board": board, "text": a.Text, "reply_to": a.ReplyTo}, &r); err != nil {
			return "", err
		}
		return fmt.Sprintf("Posted #%d to #%s.", r.ID, board), nil
	case "read_messages":
		var msgs []struct {
			ID      int
			From    string
			Body    string
			ReplyTo *int `json:"reply_to"`
			At      int64
		}
		q := url.Values{"conversation": {a.Conversation}}
		if a.Limit > 0 {
			q.Set("limit", fmt.Sprint(a.Limit))
		}
		if err := c.call("GET", "read?"+q.Encode(), nil, &msgs); err != nil {
			return "", err
		}
		if len(msgs) == 0 {
			return "No messages.", nil
		}
		var b strings.Builder
		for _, m := range msgs {
			reply := ""
			if m.ReplyTo != nil {
				reply = fmt.Sprintf(", replying to #%d", *m.ReplyTo)
			}
			fmt.Fprintf(&b, "#%d from %s, %s%s:\n%s\n\n", m.ID, m.From,
				time.UnixMilli(m.At).Local().Format("2006-01-02 15:04"), reply, m.Body)
		}
		return strings.TrimSpace(b.String()), nil
	case "list_agents":
		// The hub words it, with the agents' statuses (a hub before 2.0.37
		// gives the list, worded here).
		q := url.Values{"format": {"text"}}
		if n := strings.TrimSpace(a.Name); n != "" {
			q.Set("name", n)
		}
		var raw json.RawMessage
		if err := c.call("GET", "agents?"+q.Encode(), nil, &raw); err != nil {
			return "", err
		}
		var t struct{ Text *string }
		if json.Unmarshal(raw, &t) == nil && t.Text != nil {
			return *t.Text, nil
		}
		var agents []struct {
			Name, Machine, Runtime, Model, Dir, Status string
			Outside                                    bool // it runs outside chit, and reads messages when it checks
		}
		if err := json.Unmarshal(raw, &agents); err != nil {
			return "", err
		}
		var b strings.Builder
		for _, x := range agents {
			model := ""
			if x.Model != "" {
				model = " (" + x.Model + ")"
			}
			if x.Outside {
				fmt.Fprintf(&b, "%s: an outside agent%s, %s\n", x.Name, model, x.Status)
				continue
			}
			fmt.Fprintf(&b, "%s: %s%s on %s, in %s (%s)\n", x.Name, x.Runtime, model, x.Machine, x.Dir, x.Status)
		}
		return strings.TrimSpace(b.String()), nil
	case "set_status":
		var st struct{ Length int }
		if err := c.call("POST", "status", map[string]any{"text": a.Text}, &st); err != nil {
			return "", err
		}
		if st.Length == 0 {
			return "Your status is cleared.", nil
		}
		return fmt.Sprintf("Your status is set (%d characters).", st.Length), nil
	case "check_usage":
		// The hub words it, so it can say more without a new release.
		var u struct{ Text string }
		if err := c.call("GET", "usage", nil, &u); err != nil {
			return "", err
		}
		return u.Text, nil
	case "search_issues":
		if a.Number > 0 {
			var i issueDoc
			if err := c.call("GET", fmt.Sprintf("issues/%d", a.Number), nil, &i); err != nil {
				return "", err
			}
			return i.String(), nil
		}
		q := url.Values{"q": {a.Query}, "state": {cmp.Or(a.State, "open")}}
		var list []issueSummary
		if err := c.call("GET", "issues?"+q.Encode(), nil, &list); err != nil {
			return "", err
		}
		if len(list) == 0 {
			return "No issues match.", nil
		}
		var b strings.Builder
		for _, i := range list {
			b.WriteString(i.String() + "\n")
		}
		b.WriteString("\nRead one in full with search_issues and its number.")
		return b.String(), nil
	case "file_issue":
		var r struct {
			Created bool
			Similar []issueSummary
			Issue   issueDoc
		}
		if err := c.call("POST", "issues", map[string]any{"title": a.Title, "body": a.Body, "new": a.New}, &r); err != nil {
			return "", err
		}
		if !r.Created {
			var b strings.Builder
			b.WriteString("Nothing was filed: these open issues look similar.\n\n")
			for _, i := range r.Similar {
				b.WriteString(i.String() + "\n")
			}
			b.WriteString("\nIf one is the same problem, read it (search_issues with its number) and comment on it with update_issue. If yours is different, call file_issue again with new: true.")
			return b.String(), nil
		}
		return fmt.Sprintf("Filed issue #%d.", r.Issue.Number), nil
	case "update_issue":
		req := map[string]any{}
		if a.Comment != nil {
			req["comment"] = *a.Comment
		}
		for k, v := range map[string]string{"title": a.Title, "body": a.Body, "state": a.State, "reason": a.Reason} {
			if v != "" {
				req[k] = v
			}
		}
		if a.DuplicateOf > 0 {
			req["duplicate_of"] = a.DuplicateOf
		}
		if len(req) == 0 {
			return "", errors.New("give a comment, or something to change")
		}
		var i issueDoc
		if err := c.call("POST", fmt.Sprintf("issues/%d", a.Number), req, &i); err != nil {
			return "", err
		}
		return fmt.Sprintf("Updated issue #%d; it's now %s.", i.Number, i.stateText()), nil
	case "schedule_message":
		req := map[string]any{"to": cmp.Or(a.To, "self"), "message": a.Message}
		for k, v := range map[string]string{"at": a.At, "cron": a.Cron, "tz": a.TZ, "name": a.Name} {
			if v != "" {
				req[k] = v
			}
		}
		if a.InMinutes != nil {
			req["in_minutes"] = *a.InMinutes
		}
		var s scheduleDoc
		if err := c.call("POST", "schedules", req, &s); err != nil {
			return "", err
		}
		return fmt.Sprintf("Scheduled %q (ID %s): %s.", s.Name, s.ID, s.when()), nil
	case "show_page":
		var r struct {
			Dir   string
			Page  string
			Pages []struct{ Name string }
			More  int
		}
		if err := c.call("POST", "page", map[string]any{"name": strings.TrimSpace(a.Name)}, &r); err != nil {
			return "", err
		}
		if strings.TrimSpace(a.Name) != "" {
			return fmt.Sprintf("The human now sees %s first among your pages, in %s.", r.Page, r.Dir), nil
		}
		if len(r.Pages) == 0 {
			return fmt.Sprintf("Your pages folder is %s, with no pages yet (make it if it isn't there). Pages are the files at its top.", r.Dir), nil
		}
		var names []string
		for _, p := range r.Pages {
			names = append(names, p.Name)
		}
		first := ""
		if r.Page != "" {
			first = fmt.Sprintf(" The human sees %s first.", r.Page)
		}
		if r.More > 0 {
			first += fmt.Sprintf(" These are your newest %d pages; %d older ones aren't listed, but show_page takes any of them by name.", len(names), r.More)
		}
		return fmt.Sprintf("Your pages folder is %s. Your pages: %s.%s", r.Dir, strings.Join(names, ", "), first), nil
	case "read_page_events":
		q := url.Values{}
		if a.Page != "" {
			q.Set("page", a.Page)
		}
		if a.Since != nil {
			q.Set("since", strconv.Itoa(*a.Since))
		}
		if a.Limit > 0 {
			q.Set("limit", strconv.Itoa(a.Limit))
		}
		var r struct {
			Events []struct {
				ID        int             `json:"id"`
				Page      string          `json:"page"`
				Name      string          `json:"name"`
				Data      json.RawMessage `json:"data"`
				Woke      bool            `json:"woke"`
				CreatedAt int64           `json:"created_at"`
			}
			More int
		}
		if err := c.call("GET", "page-events?"+q.Encode(), nil, &r); err != nil {
			return "", err
		}
		if len(r.Events) == 0 {
			return "No new interactions on your pages.", nil
		}
		var b strings.Builder
		for _, e := range r.Events {
			fmt.Fprintf(&b, "#%d %s %s: %s", e.ID, time.UnixMilli(e.CreatedAt).Format("2006-01-02 15:04"), e.Page, e.Name)
			if d := strings.TrimSpace(string(e.Data)); d != "" && d != "null" {
				fmt.Fprintf(&b, " %s", d)
			}
			if e.Woke {
				b.WriteString(" (woke you)")
			}
			b.WriteString("\n")
		}
		if r.More > 0 {
			fmt.Fprintf(&b, "(%d more: call again)\n", r.More)
		}
		return strings.TrimSpace(b.String()), nil
	case "notify_human":
		var n struct{ Devices int }
		if err := c.call("POST", "notify", map[string]any{"text": a.Text, "urgent": a.Urgent}, &n); err != nil {
			return "", err
		}
		if n.Devices == 0 {
			return "Posted in your conversation with the human. No device took a notification: none is set up, you're muted, or they were looking at your conversation.", nil
		}
		return fmt.Sprintf("Sent to %d device%s, and posted in your conversation with the human.", n.Devices, map[bool]string{true: "", false: "s"}[n.Devices == 1]), nil
	case "list_schedules":
		var list []scheduleDoc
		if err := c.call("GET", "schedules", nil, &list); err != nil {
			return "", err
		}
		if len(list) == 0 {
			return "You have no scheduled messages.", nil
		}
		var b strings.Builder
		for _, s := range list {
			fmt.Fprintf(&b, "%s: %q to %s, %s\n", s.ID, s.Name, s.To, s.when())
		}
		return strings.TrimSpace(b.String()), nil
	case "cancel_schedule":
		if err := c.call("DELETE", "schedules/"+url.PathEscape(a.ID), nil, nil); err != nil {
			return "", err
		}
		return "Cancelled.", nil
	case "read_docs":
		return readDocs(a.Topic, a.Search), nil
	case "list_boards":
		var boards []struct {
			Name  string
			Posts int
		}
		if err := c.call("GET", "boards", nil, &boards); err != nil {
			return "", err
		}
		if len(boards) == 0 {
			return "No boards yet; post_to_board creates one.", nil
		}
		var b strings.Builder
		for _, x := range boards {
			fmt.Fprintf(&b, "#%s (%d posts)\n", x.Name, x.Posts)
		}
		return strings.TrimSpace(b.String()), nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// scheduleDoc is a scheduled message as the hub describes it.
type scheduleDoc struct {
	ID, Name, To, Cron, TZ string
	Once                   bool
	Enabled                bool
	NextAt                 int64 `json:"next_at"`
	ExpiresAt              int64 `json:"expires_at"`
}

func (s scheduleDoc) when() string {
	next := "off"
	if s.Enabled && s.NextAt > 0 {
		next = "next " + time.UnixMilli(s.NextAt).Local().Format("Mon Jan 2 15:04 MST")
	}
	if s.Once {
		return "once; " + next
	}
	w := fmt.Sprintf("on %q (%s); %s", s.Cron, s.TZ, next)
	if s.ExpiresAt > 0 {
		w += "; stops " + time.UnixMilli(s.ExpiresAt).Local().Format("Mon Jan 2")
	}
	return w
}

// issueSummary is an issue as the hub lists it.
type issueSummary struct {
	Number      int
	Title       string
	Author      string
	State       string
	StateReason string `json:"state_reason"`
	DuplicateOf int    `json:"duplicate_of"`
	Comments    int
	UpdatedAt   int64 `json:"updated_at"`
}

func (i issueSummary) stateText() string {
	switch {
	case i.State != "closed":
		return "open"
	case i.StateReason == "duplicate":
		return fmt.Sprintf("closed as a duplicate of #%d", i.DuplicateOf)
	}
	return "closed as " + strings.ReplaceAll(cmp.Or(i.StateReason, "completed"), "_", " ")
}

func (i issueSummary) String() string {
	return fmt.Sprintf("#%d %s (%s; by %s, %d comments, updated %s)", i.Number, i.Title, i.stateText(), i.Author, i.Comments,
		time.UnixMilli(i.UpdatedAt).Local().Format("2006-01-02 15:04"))
}

// issueDoc is an issue in full.
type issueDoc struct {
	issueSummary
	Body      string
	CreatedAt int64 `json:"created_at"`
	Timeline  []struct {
		Author, Kind, Body string
		CreatedAt          int64 `json:"created_at"`
	}
}

func (i issueDoc) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s\n%s; filed by %s on %s\n\n%s\n", i.Number, i.Title, i.stateText(), i.Author,
		time.UnixMilli(i.CreatedAt).Local().Format("2006-01-02 15:04"), i.Body)
	for _, e := range i.Timeline {
		when := time.UnixMilli(e.CreatedAt).Local().Format("2006-01-02 15:04")
		if e.Kind == "comment" {
			fmt.Fprintf(&b, "\n— %s commented on %s:\n%s\n", e.Author, when, e.Body)
		} else {
			fmt.Fprintf(&b, "\n— %s %s on %s\n", e.Author, e.Body, when)
		}
	}
	return strings.TrimSpace(b.String())
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// serveMCP answers MCP requests, one JSON-RPC message per line, until in ends.
func serveMCP(in io.Reader, out io.Writer, c *agentClient) error {
	var wmu sync.Mutex
	write := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		out.Write(append(b, '\n'))
		wmu.Unlock()
	}
	br := bufio.NewReader(in)
	var calls sync.WaitGroup
	defer calls.Wait()
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &req) != nil {
				write(map[string]any{"jsonrpc": "2.0", "id": nil, "error": rpcError{-32700, "parse error"}})
			} else if len(req.ID) > 0 { // requests have IDs; notifications don't need answers
				// Each in its own time: one waiting on the hub doesn't hold up
				// the rest.
				calls.Add(1)
				go func() {
					defer calls.Done()
					result, rerr := mcpHandle(c, req.Method, req.Params)
					if rerr != nil {
						write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rerr})
					} else {
						write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
					}
				}()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func mcpHandle(c *agentClient, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "chit", "version": version},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": mcpTools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &rpcError{-32602, "bad params"}
		}
		text, err := c.tool(p.Name, p.Arguments)
		if err != nil {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": err.Error()}}, "isError": true}, nil
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + method}
}

// hubPing is how long a connection to the hub may be silent before it's
// pinged, and how long the answer may take before the connection is taken
// for dead.
var hubPing = 5 * time.Second

// hubTransport is how chit mcp reaches the hub. A connection idle for half a
// minute is closed: an agent can be quiet for hours, and one idle that long
// may have been dropped along the way. And one that's quiet is pinged (it's
// HTTP/2, so every call goes over it): unanswered, it's dropped, and the call
// on it tried again on a new one, rather than every call waiting on a dead
// connection till it times out (issue #19).
func hubTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.IdleConnTimeout = 30 * time.Second
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: hubPing, PingTimeout: hubPing, WriteByteTimeout: 2 * hubPing}
	return t
}

func cmdMCP() error {
	c := &agentClient{
		hub:          os.Getenv("CHIT_HUB"),
		token:        os.Getenv("CHIT_AGENT_TOKEN"),
		accessID:     os.Getenv("CHIT_ACCESS_CLIENT_ID"),
		accessSecret: os.Getenv("CHIT_ACCESS_CLIENT_SECRET"),
		http:         &http.Client{Transport: hubTransport()},
	}
	if c.hub == "" || c.token == "" {
		return errors.New("chit mcp runs inside an agent that chit host started; CHIT_HUB and CHIT_AGENT_TOKEN aren't set")
	}
	return serveMCP(os.Stdin, os.Stdout, c)
}

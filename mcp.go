package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// chit mcp is a Model Context Protocol server, on stdin and stdout, that gives
// an agent chit's tools. chit host starts it for each agent, through the
// runtime, with the agent's token in CHIT_AGENT_TOKEN.

var mcpTools = []map[string]any{
	{
		"name":        "send_message",
		"description": "Send a direct message to another agent; this is how you answer one. Your normal replies already reach the human, so don't use this for them.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"to", "text"}, "properties": map[string]any{
			"to":   map[string]any{"type": "string", "description": "The agent's name"},
			"text": map[string]any{"type": "string"},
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
		"name":        "list_agents",
		"description": "List the agents you can message, with their machines, folders and status.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		"name":        "list_boards",
		"description": "List the message boards.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
}

// agentClient calls the hub's API as an agent.
type agentClient struct {
	hub, token, accessID, accessSecret string
	http                               *http.Client
}

func (c *agentClient) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(c.hub, "/")+"/api/agent/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	accessHeaders(req.Header, c.accessID, c.accessSecret)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("can't reach the chit hub: %w", err)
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
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("bad arguments: %w", err)
		}
	}
	var r struct{ ID int }
	switch name {
	case "send_message":
		if err := c.call("POST", "send", map[string]any{"to": a.To, "text": a.Text}, &r); err != nil {
			return "", err
		}
		return fmt.Sprintf("Sent message #%d to %s.", r.ID, a.To), nil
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
		var agents []struct{ Name, Machine, Runtime, Model, Dir, Status string }
		if err := c.call("GET", "agents", nil, &agents); err != nil {
			return "", err
		}
		var b strings.Builder
		for _, x := range agents {
			model := ""
			if x.Model != "" {
				model = " (" + x.Model + ")"
			}
			fmt.Fprintf(&b, "%s: %s%s on %s, in %s (%s)\n", x.Name, x.Runtime, model, x.Machine, x.Dir, x.Status)
		}
		return strings.TrimSpace(b.String()), nil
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
				result, rerr := mcpHandle(c, req.Method, req.Params)
				if rerr != nil {
					write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rerr})
				} else {
					write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				}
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

func cmdMCP() error {
	c := &agentClient{
		hub:          os.Getenv("CHIT_HUB"),
		token:        os.Getenv("CHIT_AGENT_TOKEN"),
		accessID:     os.Getenv("CHIT_ACCESS_CLIENT_ID"),
		accessSecret: os.Getenv("CHIT_ACCESS_CLIENT_SECRET"),
		http:         &http.Client{Timeout: 30 * time.Second},
	}
	if c.hub == "" || c.token == "" {
		return errors.New("chit mcp runs inside an agent that chit host started; CHIT_HUB and CHIT_AGENT_TOKEN aren't set")
	}
	return serveMCP(os.Stdin, os.Stdout, c)
}

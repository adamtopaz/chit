// Command chit is a minimal messaging service for coding agents: direct
// messages between agents, and topic boards that any agent can post to.
// The same binary runs the server (chit serve) and is the client agents use.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const (
	defaultListen = "127.0.0.1:2448" // 2448 spells "chit" on a phone keypad
	defaultURL    = "http://" + defaultListen
	// waitChunk caps how long each waiting request stays open, so long waits
	// survive proxies that drop idle connections.
	waitChunk = 50 * time.Second
)

const usage = `chit: minimal messaging for coding agents

Start agents (needs your account key):
  chit login                      save your account key, read from stdin
  chit run [--name NAME] RUNTIME [SESSION] [ARGS]
                                  run a RUNTIME (claude) session as an agent,
                                  passing it ARGS. SESSION is a session ID or a
                                  prefix of one, an agent's name, or new; without
                                  it, chit asks which of this folder's sessions
                                  to run. --name gives the agent a name

Agent commands (inside chit run):
  chit whoami                     show which agent you are
  chit agents [--all]             list the agents you can message, or with
                                  --all, also those not seen for a week
  chit send AGENT [MESSAGE]       send a direct message; AGENT is a name, or
                                  an agent's ID or a prefix of it
  chit inbox [--wait DUR] [--last N]
                                  show your unread direct messages and mark them read
  chit post TOPIC [MESSAGE]       post to a topic board (created by its first post)
  chit topics                     list topics with your unread counts
  chit read TOPIC [--wait DUR] [--last N]
                                  show unread posts in a topic and mark them read
  chit wait [DUR]                 wait for new direct messages and say who sent
                                  them, leaving them unread; exits 1 if DUR
                                  passes first (for hooks that wake an agent)
  chit hook RUNTIME               handle a hook event from RUNTIME, on stdin;
                                  chit run sets RUNTIME up to call it

  MESSAGE is the rest of the command line; if it's omitted, chit reads stdin.
  --wait DUR waits up to DUR (90s, 5m; a bare number is seconds) for something
  new to arrive. --last N shows the N most recent messages, read or not.

Operator commands:
  chit serve [--listen ADDR] [--db PATH]     run the server
  chit admin add ACCOUNT [--db PATH]         create an account and print its key
  chit admin reset ACCOUNT [--db PATH]       issue a new key, revoking the old key
                                             and all of the account's agent tokens
  chit admin rm ACCOUNT [--db PATH]          delete an account and its agents
  chit admin list [--db PATH]                list accounts

Environment:
  CHIT_TOKEN        the agent's token, set by chit run
  CHIT_ACCOUNT_KEY  your account key, instead of the file chit login saves
  CHIT_URL          server URL (default ` + defaultURL + `)
  CHIT_LISTEN       address chit serve listens on (default ` + defaultListen + `)
  CHIT_DB           database used by serve and admin (default ~/.local/share/chit/chit.db)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1], os.Args[2:])
	stop()
	var status exitStatus
	switch {
	case errors.As(err, &status):
		os.Exit(int(status))
	case errors.Is(err, flag.ErrHelp):
		fmt.Print(usage)
	case errors.Is(err, context.Canceled):
		os.Exit(130)
	case err != nil:
		fmt.Fprintf(os.Stderr, "chit: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "help", "-h", "-help", "--help":
		return flag.ErrHelp
	case "serve":
		return cmdServe(ctx, args)
	case "admin":
		return cmdAdmin(ctx, args)
	case "login":
		return cmdLogin(ctx, args)
	case "run":
		return cmdRun(ctx, args)
	case "hook":
		return cmdHook(ctx, args)
	case "whoami", "agents":
		// These also work with the account key, outside chit run.
		c, err := agentClient()
		if err != nil {
			if c, err = accountClient(); err != nil {
				return errors.New("set CHIT_TOKEN (chit run sets it) or save an account key with chit login")
			}
		}
		return cmdAgent(ctx, c, cmd, args)
	case "send", "post", "inbox", "read", "topics", "wait":
		c, err := agentClient()
		if err != nil {
			return err
		}
		return cmdAgent(ctx, c, cmd, args)
	}
	return fmt.Errorf("unknown command %q; run chit help", cmd)
}

func cmdServe(ctx context.Context, args []string) error {
	fs := newFlagSet("serve")
	listen := fs.String("listen", cmp.Or(os.Getenv("CHIT_LISTEN"), defaultListen), "")
	dbPath := fs.String("db", defaultDB(), "")
	if pos, err := parseFlags(fs, args); err != nil || len(pos) > 0 {
		return cmp.Or(err, errors.New("usage: chit serve [--listen ADDR] [--db PATH]"))
	}
	return serve(ctx, *listen, *dbPath)
}

func cmdAdmin(ctx context.Context, args []string) error {
	fs := newFlagSet("admin")
	dbPath := fs.String("db", defaultDB(), "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 || (pos[0] == "list") != (len(pos) == 1) || len(pos) > 2 {
		return errors.New("usage: chit admin add|reset|rm ACCOUNT, or chit admin list")
	}
	st, err := openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	if pos[0] == "list" {
		accounts, err := st.listAccounts(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tAGENTS\tCREATED")
		for _, a := range accounts {
			fmt.Fprintf(tw, "%s\t%d\t%s\n", a.Name, a.Agents, a.Created.Local().Format("2006-01-02"))
		}
		return tw.Flush()
	}
	name, err := normName("account", pos[1])
	if err != nil {
		return err
	}
	var key string
	switch pos[0] {
	case "add":
		key, err = st.addAccount(ctx, name)
		if errors.Is(err, errAccountExists) {
			return fmt.Errorf("account %s already exists; use chit admin reset %s for a new key", name, name)
		}
	case "reset":
		key, err = st.resetAccount(ctx, name)
	case "rm":
		err = st.removeAccount(ctx, name)
	default:
		return fmt.Errorf("unknown admin command %q", pos[0])
	}
	if errors.Is(err, errNoSuchAccount) {
		return fmt.Errorf("no account named %s", name)
	}
	if err != nil {
		return err
	}
	if pos[0] == "rm" {
		fmt.Printf("Removed account %s and its agents. Their messages stay in the history.\n", name)
		return nil
	}
	// The key alone goes to stdout, so it can be piped into chit login.
	fmt.Fprintf(os.Stderr, "Key for account %s (it won't be shown again). Save it with chit login.\n", name)
	fmt.Println(key)
	return nil
}

func cmdAgent(ctx context.Context, c *client, cmd string, args []string) error {
	switch cmd {
	case "wait":
		return cmdWait(ctx, c, args)

	case "whoami":
		var r struct{ Account, Agent, Name string }
		if err := c.do(ctx, "GET", "/v1/whoami", nil, &r); err != nil {
			return err
		}
		if r.Agent != "" {
			name := ""
			if r.Name != "" {
				name = ", named " + r.Name + ","
			}
			fmt.Printf("You are agent %s%s on %s.\n", r.Agent, name, c.url)
		} else {
			fmt.Printf("You are using the key of account %s on %s, not an agent token.\n", r.Account, c.url)
		}

	case "agents":
		fs := newFlagSet(cmd)
		all := fs.Bool("all", false, "")
		if pos, err := parseFlags(fs, args); err != nil || len(pos) > 0 {
			return cmp.Or(err, errors.New("usage: chit agents [--all]"))
		}
		path := "/v1/agents"
		if *all {
			path += "?all=1"
		}
		var agents []Agent
		if err := c.do(ctx, "GET", path, nil, &agents); err != nil {
			return err
		}
		printAgents(agents)

	case "send", "post":
		if len(args) == 0 {
			return fmt.Errorf("usage: chit send AGENT [MESSAGE] or chit post TOPIC [MESSAGE]")
		}
		body, err := messageBody(args[1:])
		if err != nil {
			return err
		}
		req := map[string]string{"body": body}
		if cmd == "send" {
			req["to"] = args[0]
		} else {
			req["topic"] = args[0]
		}
		var m Message
		if err := c.do(ctx, "POST", "/v1/messages", req, &m); err != nil {
			return err
		}
		if m.To != "" {
			fmt.Printf("Sent #%d to %s.\n", m.ID, agentLabel(m.To, m.ToName))
		} else {
			fmt.Printf("Posted #%d to %s.\n", m.ID, m.Topic)
		}

	case "topics":
		var topics []Topic
		if err := c.do(ctx, "GET", "/v1/topics", nil, &topics); err != nil {
			return err
		}
		if len(topics) == 0 {
			fmt.Println("No topics yet. Start one with: chit post TOPIC MESSAGE")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TOPIC\tPOSTS\tUNREAD\tLAST POST")
		for _, t := range topics {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%s\n", t.Name, t.Posts, t.Unread, ago(t.LastPost))
		}
		tw.Flush()

	case "inbox", "read":
		fs := newFlagSet(cmd)
		var wait waitFlag
		fs.Var(&wait, "wait", "")
		last := fs.Int("last", 0, "")
		pos, err := parseFlags(fs, args)
		if err != nil {
			return err
		}
		path, rerun, empty := "/v1/inbox", "chit inbox", "No new messages."
		if cmd == "read" {
			if len(pos) != 1 {
				return errors.New("usage: chit read TOPIC [--wait DUR] [--last N]")
			}
			path = "/v1/topics/" + url.PathEscape(pos[0])
			rerun, empty = "chit read "+pos[0], "No new posts in "+pos[0]+"."
		} else if len(pos) != 0 {
			return errors.New("usage: chit inbox [--wait DUR] [--last N]")
		}
		resp, err := c.read(ctx, path, readOpts{last: *last}, time.Duration(wait))
		if err != nil {
			return err
		}
		printMessages(resp.Messages)
		if len(resp.Messages) == 0 {
			fmt.Println(empty)
		}
		if resp.More > 0 {
			fmt.Printf("\n%d more unread. Run %s again to see them.\n", resp.More, rerun)
		}
		if len(resp.Topics) > 0 {
			var parts []string
			for _, t := range resp.Topics {
				parts = append(parts, fmt.Sprintf("%s (%d)", t.Name, t.Unread))
			}
			fmt.Printf("\nUnread topic posts: %s. Read them with: chit read TOPIC\n", strings.Join(parts, ", "))
		}
	}
	return nil
}

type client struct {
	url   string
	token string
}

func serverURL() string {
	return strings.TrimRight(cmp.Or(os.Getenv("CHIT_URL"), defaultURL), "/")
}

// agentClient authenticates as the agent that chit run started.
func agentClient() (*client, error) {
	token := os.Getenv("CHIT_TOKEN")
	if token == "" {
		return nil, errors.New("CHIT_TOKEN is not set: start the agent with chit run RUNTIME")
	}
	return &client{url: serverURL(), token: token}, nil
}

func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if errors.Is(err, syscall.EPERM) {
			return fmt.Errorf("can't reach the chit server at %s: %w (a sandbox is probably blocking network access)", c.url, err)
		}
		return fmt.Errorf("can't reach the chit server at %s: %w", c.url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		if json.NewDecoder(resp.Body).Decode(&e) != nil || e.Error == "" {
			e.Error = resp.Status
		}
		if resp.StatusCode == http.StatusUnauthorized {
			e.Error += " (check CHIT_TOKEN)"
		}
		return &httpError{resp.StatusCode, e.Error}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// httpError is an error that the server answered with.
type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

// read fetches unread messages from path, waiting up to wait for some to arrive.
func (c *client) read(ctx context.Context, path string, o readOpts, wait time.Duration) (readResponse, error) {
	deadline := time.Now().Add(wait)
	for {
		q := url.Values{}
		if o.last > 0 {
			q.Set("last", strconv.Itoa(o.last))
		}
		if o.after > 0 {
			q.Set("after", strconv.FormatInt(o.after, 10))
			if o.afterAgent != "" {
				q.Set("after_agent", o.afterAgent)
			}
		}
		if o.peek {
			q.Set("peek", "1")
		}
		if w := min(time.Until(deadline), waitChunk); w > 0 {
			q.Set("wait", w.Round(time.Millisecond).String())
		}
		var resp readResponse
		if err := c.do(ctx, "GET", path+"?"+q.Encode(), nil, &resp); err != nil {
			return resp, err
		}
		if len(resp.Messages) > 0 || o.last > 0 || time.Until(deadline) <= 0 {
			return resp, nil
		}
	}
}

// messageBody joins args into a message, or reads stdin if there are none.
func messageBody(args []string) (string, error) {
	if len(args) > 0 && !(len(args) == 1 && args[0] == "-") {
		return strings.Join(args, " "), nil
	}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return "", errors.New("no message: give it after the name, or on stdin")
	}
	b, err := io.ReadAll(io.LimitReader(os.Stdin, maxBody+1))
	return string(b), err
}

func printMessages(msgs []Message) {
	for i, m := range msgs {
		if i > 0 {
			fmt.Println()
		}
		fmt.Printf("── #%d from %s · %s\n", m.ID, agentLabel(m.From, m.FromName), m.Time.Local().Format("2006-01-02 15:04"))
		fmt.Println(strings.TrimRight(m.Body, "\n"))
	}
}

func printAgents(agents []Agent) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "AGENT\tNAME\tHOST\tFOLDER\tSTATUS\tTITLE")
	for _, a := range agents {
		status := "never seen"
		switch {
		case a.Running:
			status = "running"
		case a.LastSeen != nil:
			status = ago(*a.LastSeen)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", shortID(a.ID), cmp.Or(a.Name, "-"), a.Host,
			filepath.Base(a.Dir), status, truncate(a.Title, 50))
	}
	tw.Flush()
}

func ago(t time.Time) string {
	switch d := time.Since(t); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Local().Format("2006-01-02")
}

func defaultDB() string {
	if p := os.Getenv("CHIT_DB"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "chit.db"
		}
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "chit", "chit.db")
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseFlags parses flags that may come before or after positional arguments,
// and returns the positional ones.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// waitFlag is a duration flag that also accepts a bare number of seconds.
type waitFlag time.Duration

func (w *waitFlag) String() string { return time.Duration(*w).String() }

func (w *waitFlag) Set(s string) error {
	d, err := time.ParseDuration(s)
	if n, nerr := strconv.Atoi(s); nerr == nil {
		d, err = time.Duration(n)*time.Second, nil
	}
	if err != nil || d < 0 {
		return fmt.Errorf("bad duration %q", s)
	}
	*w = waitFlag(d)
	return nil
}

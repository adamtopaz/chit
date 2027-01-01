package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/term"
)

// hostConfig is this machine's configuration, which chit host saves the first
// time it runs, from the join code it asks for.
type hostConfig struct {
	Hub          string   `json:"hub"`
	Token        string   `json:"token"`
	AccessID     string   `json:"access_client_id,omitempty"`
	AccessSecret string   `json:"access_client_secret,omitempty"`
	Roots        []string `json:"roots,omitempty"`        // folders agents may run in; default: home
	IdleTimeout  string   `json:"idle_timeout,omitempty"` // stop an idle agent's process after this; default 5m, 0 never

	path     string // the file it was read from, and is saved to
	joinFile string // set if the credentials come from a join code file (CHIT_JOIN_FILE), which chit doesn't write
}

// errNoCredentials means the machine hasn't joined a hub yet.
var errNoCredentials = errors.New("this machine hasn't joined a hub")

func defaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "host.json"
	}
	return filepath.Join(dir, "chit", "host.json")
}

// loadHostConfig reads path, if it exists. Secrets never come from the
// command line or the environment, which other processes of the same user can
// read; a service can name a file that holds the join code in CHIT_JOIN_FILE.
// It returns errNoCredentials, with the rest of the configuration, if the
// machine hasn't joined a hub.
func loadHostConfig(path string) (hostConfig, error) {
	c := hostConfig{path: path}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &c); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	if f := os.Getenv("CHIT_JOIN_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return c, err
		}
		j, err := parseJoinCode(string(b))
		if err != nil {
			return c, fmt.Errorf("%s: %w", f, err)
		}
		c.Hub, c.Token, c.AccessID, c.AccessSecret, c.joinFile = j.Hub, j.Token, j.AccessID, j.AccessSecret, f
	}
	c.Hub = cmp.Or(os.Getenv("CHIT_HUB"), c.Hub)
	if len(c.Roots) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			c.Roots = []string{home}
		}
	}
	if c.Hub == "" || c.Token == "" {
		return c, errNoCredentials
	}
	return c, nil
}

// parseJoinCode reads a join code: "chit_join_" and base64url-encoded JSON
// with the hub's URL, the machine's token and, for a hub behind Cloudflare
// Access, a service token.
func parseJoinCode(code string) (hostConfig, error) {
	var c hostConfig
	rest, ok := strings.CutPrefix(strings.TrimSpace(code), "chit_join_")
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if !ok || err != nil || json.Unmarshal(b, &c) != nil || c.Hub == "" || !strings.HasPrefix(c.Token, "chit_host_") {
		return c, errors.New("that isn't a join code; copy it again from the hub's web app")
	}
	return c, nil
}

// join sets the hub and credentials from a join code.
func (c *hostConfig) join(j hostConfig) {
	c.Hub, c.Token, c.AccessID, c.AccessSecret = j.Hub, j.Token, j.AccessID, j.AccessSecret
}

// save writes the configuration to its file, readable only by this user.
func (c hostConfig) save() error {
	if c.joinFile != "" {
		return fmt.Errorf("this machine's credentials come from %s (CHIT_JOIN_FILE), which chit doesn't write", c.joinFile)
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(c.path, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Chmod(c.path, 0o600)
}

// readJoinCode asks for a join code: without echo if in is a terminal, so it
// stays out of the screen and scrollback, or else as the first line of in.
func readJoinCode(in *os.File, prompt string) (hostConfig, error) {
	var line string
	if term.IsTerminal(int(in.Fd())) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(int(in.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return hostConfig{}, err
		}
		line = string(b)
	} else {
		var err error
		line, err = bufio.NewReader(io.LimitReader(in, 64<<10)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return hostConfig{}, err
		}
	}
	if strings.TrimSpace(line) == "" {
		return hostConfig{}, errors.New("no join code given; copy it from the hub's web app (Machines, +)")
	}
	return parseJoinCode(line)
}

// accessHeaders authenticates to Cloudflare Access, if the hub is behind it.
func accessHeaders(h http.Header, id, secret string) {
	if id != "" && secret != "" {
		h.Set("CF-Access-Client-Id", id)
		h.Set("CF-Access-Client-Secret", secret)
	}
}

// host runs this machine's agents for the hub.
type host struct {
	cfgMu sync.Mutex // guards cfg, whose credentials rotation changes
	cfg   hostConfig
	idle  time.Duration
	chit  string // this executable, which agents run as their MCP server
	out   chan []byte

	mu           sync.Mutex
	agents       map[string]*agent
	limitsProbed time.Time // when probeLimits last ran

	// The runtimes as the hub last heard of them, and their versions: see
	// checkRuntimes.
	rtMu       sync.Mutex
	rtVersions map[string]string
	rtSent     string
	checkingRT atomic.Bool

	upd     *updater     // set with --auto-update, under systemd
	closing atomic.Bool  // it's about to run a new chit: start no agent processes
	queued  atomic.Int64 // messages queued for the hub
	wrote   atomic.Int64 // and written to it
	synced  chan struct{}
	once    sync.Once // closes synced, at the hub's first sync
}

func newHost(cfg hostConfig) (*host, error) {
	idle, err := time.ParseDuration(cmp.Or(cfg.IdleTimeout, "5m"))
	if err == nil && idle < 0 {
		err = errors.New("it's negative")
	}
	if err != nil {
		return nil, fmt.Errorf("idle_timeout: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		exe = "chit"
	}
	return &host{cfg: cfg, idle: idle, chit: exe, out: make(chan []byte, 4096), agents: map[string]*agent{}, synced: make(chan struct{})}, nil
}

// send queues a message for the hub; it waits in the queue while disconnected.
func (h *host) send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case h.out <- b:
		h.queued.Add(1)
	default:
		log.Printf("the queue to the hub is full; dropping a message")
	}
}

// flush waits, for at most d, for the messages queued for the hub so far to
// be written to it: before the host stops, say to tell the hub it's updating.
func (h *host) flush(d time.Duration) {
	want := h.queued.Load()
	for end := time.Now().Add(d); h.wrote.Load() < want && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

// run keeps the host connected to the hub until ctx ends.
func (h *host) run(ctx context.Context) error {
	go cleanAttachments()
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				h.checkRuntimes()
			}
		}
	}()
	backoff := time.Second
	for {
		start := time.Now()
		err := h.connect(ctx)
		if ctx.Err() != nil {
			h.stopAll()
			return nil
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		if errors.Is(err, errRejected) && h.config().joinFile == "" && term.IsTerminal(int(os.Stdin.Fd())) {
			j, jerr := readJoinCode(os.Stdin, "The hub rejected this machine's token; it may have been rotated.\n"+
				"Paste the machine's new join code from the hub's web app (input is hidden): ")
			if jerr == nil {
				jerr = h.rejoin(j)
			}
			if jerr == nil {
				continue
			}
			log.Print(jerr)
		}
		if errors.Is(err, errRejected) {
			backoff = 5 * time.Minute // it won't work again until someone acts
		}
		log.Printf("disconnected from the hub: %v; reconnecting in %v", err, backoff)
		select {
		case <-ctx.Done():
			h.stopAll()
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// config returns a copy of the host's configuration.
func (h *host) config() hostConfig {
	h.cfgMu.Lock()
	defer h.cfgMu.Unlock()
	return h.cfg
}

// rejoin replaces the host's credentials with those in a join code, and saves
// them if the configuration lives in a file chit writes.
func (h *host) rejoin(j hostConfig) error {
	h.cfgMu.Lock()
	defer h.cfgMu.Unlock()
	h.cfg.join(j)
	return h.cfg.save()
}

func (h *host) hubURL(path string) string {
	u := strings.TrimRight(h.config().Hub, "/") + path
	if rest, ok := strings.CutPrefix(u, "https://"); ok {
		return "wss://" + rest
	}
	if rest, ok := strings.CutPrefix(u, "http://"); ok {
		return "ws://" + rest
	}
	return u
}

// hostPing is how often the host pings the hub, and hostSilence how long it
// waits to hear from it (an answer to a ping, if nothing else) before it
// takes the connection for dead.
var (
	hostPing    = 25 * time.Second
	hostSilence = 70 * time.Second
)

// errRejected means the hub refused this machine's token: it was rotated, or
// the machine was removed.
var errRejected = errors.New("the hub rejected this machine's token")

func (h *host) connect(ctx context.Context) error {
	cfg := h.config()
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+cfg.Token)
	accessHeaders(hdr, cfg.AccessID, cfg.AccessSecret)
	c, resp, err := websocket.Dial(ctx, h.hubURL("/api/host"), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return errRejected
		}
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(16 << 20)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := c.Write(cctx, websocket.MessageText, h.hello()); err != nil {
		return err
	}
	log.Printf("connected to %s (chit %s)", cfg.Hub, versionString())
	go h.probeLimits()
	// The hub answers every ping: a connection it has said nothing on for
	// hostSilence is dead, though nothing says so (a network that dropped it
	// without a word), and is replaced rather than waited on.
	var heard atomic.Int64
	heard.Store(time.Now().UnixNano())
	silent := make(chan error, 1)
	go func() {
		t := time.NewTicker(hostSilence / 7)
		defer t.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-t.C:
				if d := time.Since(time.Unix(0, heard.Load())); d > hostSilence {
					silent <- fmt.Errorf("no word from the hub for %v", d.Round(time.Second))
					cancel()
					c.CloseNow()
					return
				}
			}
		}
	}()
	werr := make(chan error, 1)
	go func() {
		ping := time.NewTicker(hostPing)
		defer ping.Stop()
		for {
			var b []byte
			queued := false
			select {
			case <-cctx.Done():
				return
			case b = <-h.out:
				queued = true
			case <-ping.C:
				b = []byte("ping")
			}
			if err := c.Write(cctx, websocket.MessageText, b); err != nil {
				werr <- err
				cancel()
				return
			}
			if queued {
				h.wrote.Add(1)
			}
		}
	}()
	for {
		_, b, err := c.Read(cctx)
		if err != nil {
			// Silence first: the watchdog says so before it cancels, which
			// also makes a write fail, and a select picks at random among
			// what's ready.
			select {
			case e := <-silent:
				return e
			default:
			}
			select {
			case e := <-werr:
				return e
			default:
				return err
			}
		}
		heard.Store(time.Now().UnixNano())
		if string(b) == "pong" {
			continue
		}
		var m hubMessage
		if err := json.Unmarshal(b, &m); err != nil {
			log.Printf("bad message from the hub: %v", err)
			continue
		}
		h.handle(m)
	}
}

type runtimeInfo struct {
	Name     string    `json:"name"`
	Title    string    `json:"title"`
	Version  string    `json:"version"`
	Settings []Setting `json:"settings"`
}

// runtimeInfos says which runtimes this machine has, their versions and
// settings. A runtime whose version changed since it last looked, as when the
// human upgrades Claude Code or Codex, asks again about its models.
func (h *host) runtimeInfos() []runtimeInfo {
	versions := map[string]string{}
	for _, rt := range runtimes {
		versions[rt.Name()] = rt.Version()
	}
	h.rtMu.Lock()
	was := h.rtVersions
	h.rtVersions = versions
	h.rtMu.Unlock()
	rts := []runtimeInfo{}
	for _, rt := range runtimes {
		v := versions[rt.Name()]
		if old, ok := was[rt.Name()]; ok && old != v {
			log.Printf("%s is now %s (it was %s)", rt.Title(), cmp.Or(v, "gone"), cmp.Or(old, "missing"))
			if f, ok := rt.(ModelForgetter); ok {
				f.ForgetModels()
			}
		}
		if v != "" {
			rts = append(rts, runtimeInfo{rt.Name(), rt.Title(), v, rt.Settings()})
		}
	}
	sort.Slice(rts, func(i, j int) bool { return rts[i].Name < rts[j].Name })
	return rts
}

// checkRuntimes looks at the runtimes again, and tells the hub if anything
// changed: a new version, or new models in their settings. The host does so
// when it starts an agent's process, and hourly, so an upgrade shows without
// restarting the host.
func (h *host) checkRuntimes() {
	if !h.checkingRT.CompareAndSwap(false, true) {
		return
	}
	defer h.checkingRT.Store(false)
	rts := h.runtimeInfos()
	b, _ := json.Marshal(rts)
	h.rtMu.Lock()
	changed := string(b) != h.rtSent
	h.rtSent = string(b)
	h.rtMu.Unlock()
	if changed {
		h.send(map[string]any{"type": "runtimes", "runtimes": rts})
	}
}

func (h *host) hello() []byte {
	rts := h.runtimeInfos()
	if b, err := json.Marshal(rts); err == nil {
		h.rtMu.Lock()
		h.rtSent = string(b)
		h.rtMu.Unlock()
	}
	hostname, _ := os.Hostname()
	b, _ := json.Marshal(map[string]any{
		"type": "hello", "hostname": hostname, "version": version, "protocol": protocol, "commit": buildCommit(),
		"roots": h.cfg.Roots, "runtimes": rts,
		// Whether it updates itself (--auto-update, under systemd), so the
		// human can ask it to from its page.
		"auto_update": h.upd != nil,
	})
	return b
}

// hubMessage is anything the hub sends a host.
type hubMessage struct {
	Type   string          `json:"type"`
	Agent  json.RawMessage `json:"agent"` // an agent's ID, or for upsert its configuration
	Agents []agentConfig   `json:"agents"`
	Text   string          `json:"text"`
	Action string          `json:"action"`
	ID     string          `json:"id"`
	Allow  bool            `json:"allow"`
	Note   string          `json:"note"`
	// In answer: allow for the session, the answers to questions, and the
	// permission mode to carry out a plan in.
	Session bool                `json:"session"`
	Answers map[string][]string `json:"answers"`
	Mode    string              `json:"mode"`
	Steer   bool                `json:"steer"`  // in deliver: into the turn under way
	Images  []string            `json:"images"` // in deliver: paths of attached images the agent is to see
	Tag     string              `json:"tag"`    // in deliver: to report it undelivered by
	Method  string              `json:"method"`
	Params  json.RawMessage     `json:"params"`
	Now     bool                `json:"now"`    // in update: now, whatever the agents are doing
	Cancel  bool                `json:"cancel"` // in update: not now after all
	Hub     struct {
		Version  string `json:"version"`
		Protocol int    `json:"protocol"`
	} `json:"hub"` // in sync: the hub's release
}

// agentConfig is an agent as the hub describes it to its host.
type agentConfig struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Runtime      string            `json:"runtime"`
	Dir          string            `json:"dir"`
	Settings     map[string]string `json:"settings"`
	SessionID    *string           `json:"session_id"`
	Token        string            `json:"token"`
	Instructions string            `json:"instructions"`
}

func (h *host) handle(m hubMessage) {
	var id string
	json.Unmarshal(m.Agent, &id)
	switch m.Type {
	case "sync":
		h.once.Do(func() { close(h.synced) })
		if h.upd != nil {
			h.upd.hubVersion(m.Hub.Version)
		} else if n := versionNotice(m.Hub.Version, m.Hub.Protocol); n != "" {
			log.Print(n)
		}
		keep := map[string]bool{}
		for _, cfg := range m.Agents {
			keep[cfg.ID] = true
			h.upsert(cfg)
		}
		h.mu.Lock()
		var gone []*agent
		for aid, a := range h.agents {
			if !keep[aid] {
				gone = append(gone, a)
				delete(h.agents, aid)
			}
		}
		all := make([]*agent, 0, len(h.agents))
		for _, a := range h.agents {
			all = append(all, a)
		}
		h.mu.Unlock()
		for _, a := range gone {
			a.do(a.remove)
		}
		for _, a := range all {
			a.do(a.resync)
		}
	case "upsert":
		var cfg agentConfig
		if json.Unmarshal(m.Agent, &cfg) == nil {
			h.upsert(cfg)
		}
	case "remove":
		h.mu.Lock()
		a := h.agents[id]
		delete(h.agents, id)
		h.mu.Unlock()
		if a != nil {
			a.do(a.remove)
		}
	case "deliver":
		if a := h.agent(id); a != nil {
			a.do(func() { a.deliver(m.Text, m.Steer, m.Tag, m.Images) })
		}
	case "action":
		if a := h.agent(id); a != nil {
			a.do(func() { a.action(m.Action) })
		}
	case "answer":
		if a := h.agent(id); a != nil {
			a.do(func() {
				a.answer(m.ID, Answer{Allow: m.Allow, Note: m.Note, Session: m.Session, Answers: m.Answers, Mode: m.Mode})
			})
		}
	case "scan_pages":
		// The agent chose a page to show: the hub wants its pages as they are.
		if a := h.agent(id); a != nil {
			go a.reportPages(true)
		}
	case "restart_agents":
		// The human restarted the machine from its page, say because an
		// agent went without chit's tools (issue #15). Each agent's process
		// restarts in the same session: idle ones at once, busy ones when
		// their turn ends. The hub then closes the connection, and the host
		// reconnects.
		log.Printf("the human restarted this machine: restarting its agents")
		h.mu.Lock()
		all := make([]*agent, 0, len(h.agents))
		for _, a := range h.agents {
			all = append(all, a)
		}
		h.mu.Unlock()
		for _, a := range all {
			a.do(a.restartProcess)
		}
	case "update":
		// The human asked, from the machine's page, to update it: now,
		// whatever its agents are doing, or as soon as they're idle (the
		// hub asks the busy ones to pause); or not to force it after all.
		if h.upd == nil {
			log.Printf("the human asked to update this host, which doesn't update itself: run chit host with --auto-update, under systemd")
			h.send(map[string]any{"type": "update_state", "state": "manual", "note": "it doesn't update itself: run chit host with --auto-update, under systemd"})
			return
		}
		switch {
		case m.Cancel:
			log.Printf("the human called off updating this host now; it updates when its agents are idle")
		case m.Now:
			log.Printf("the human asked to update this host now, whatever its agents are doing")
		default:
			log.Printf("the human asked to update this host when its agents are idle")
		}
		h.upd.ask(m.Now, m.Cancel)
	case "refresh_limits":
		go h.probeLimits()
	case "rpc":
		go func() {
			result, err := h.rpc(m.Method, m.Params)
			reply := map[string]any{"type": "rpc_result", "id": m.ID, "result": result}
			if err != nil {
				reply = map[string]any{"type": "rpc_result", "id": m.ID, "error": err.Error()}
			}
			h.send(reply)
		}()
	}
}

func (h *host) agent(id string) *agent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.agents[id]
}

func (h *host) upsert(cfg agentConfig) {
	h.mu.Lock()
	a := h.agents[cfg.ID]
	if a == nil {
		a = newAgent(h, cfg)
		h.agents[cfg.ID] = a
		h.mu.Unlock()
		a.do(a.resync)
		return
	}
	h.mu.Unlock()
	a.do(func() { a.update(cfg) })
}

func (h *host) stopAll() {
	h.mu.Lock()
	all := make([]*agent, 0, len(h.agents))
	for _, a := range h.agents {
		all = append(all, a)
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, a := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.stopProcess()
		}()
	}
	wg.Wait()
}

// ---------- folders and sessions, for the web app ----------

func (h *host) rpc(method string, params json.RawMessage) (any, error) {
	var p struct {
		Path    string `json:"path"`
		Dir     string `json:"dir"`
		Runtime string `json:"runtime"`
	}
	json.Unmarshal(params, &p)
	switch method {
	case "rotate":
		// New credentials from the hub, after the human rotated them.
		var j hostConfig
		if err := json.Unmarshal(params, &j); err != nil || !strings.HasPrefix(j.Token, "chit_host_") {
			return nil, errors.New("bad credentials")
		}
		j.Hub = h.config().Hub
		if err := h.rejoin(j); err != nil {
			// It still uses them until it stops; tell the human to update the file.
			return map[string]any{"saved": false, "note": err.Error()}, nil
		}
		log.Printf("the hub rotated this machine's credentials; saved them in %s", h.config().path)
		return map[string]any{"saved": true}, nil
	case "put_file", "get_file", "delete_file":
		var f struct {
			Agent, ID, Name, Data string
			First, Last           bool
			Offset, Length        int64
		}
		json.Unmarshal(params, &f)
		switch method {
		case "put_file":
			return putFile(f.Agent, f.ID, f.Name, f.Data, f.First, f.Last)
		case "get_file":
			return getFile(f.Agent, f.ID, f.Offset, f.Length)
		}
		return deleteFile(f.Agent, f.ID)
	case "list_dir":
		return h.listDir(p.Path)
	case "list_pages", "read_page":
		var f struct {
			Agent, Name    string
			Offset, Length int64
		}
		json.Unmarshal(params, &f)
		a := h.agent(f.Agent)
		if a == nil {
			return nil, errors.New("no such agent on this machine")
		}
		dir, err := a.pagesDir()
		if err != nil {
			return nil, err
		}
		if method == "list_pages" {
			pages, more, err := listPages(dir)
			if err != nil {
				return nil, err
			}
			go a.reportPages(false) // the hub keeps the list too
			return map[string]any{"dir": dir, "pages": pages, "more": more}, nil
		}
		return readPage(dir, f.Name, f.Offset, f.Length)
	case "read_file":
		// A file an agent's message names, for the human to read.
		var f struct {
			Agent, Path    string
			Offset, Length int64
		}
		json.Unmarshal(params, &f)
		return h.readFile(f.Agent, f.Path, f.Offset, f.Length)
	case "check_files", "pack_files", "read_pack", "drop_pack":
		// Files for the human's terminal, end to end encrypted (pack.go).
		var f struct {
			Agent, ID, Folder, Recipient string
			Paths                        []string
			Offset, Length               int64
		}
		json.Unmarshal(params, &f)
		switch method {
		case "check_files":
			files, total, err := h.checkFiles(f.Agent, f.Paths)
			if err != nil {
				return nil, err
			}
			return map[string]any{"files": files, "total": total}, nil
		case "pack_files":
			return h.makePack(f.Agent, f.ID, f.Folder, f.Recipient, f.Paths)
		case "read_pack":
			return readPack(f.ID, f.Offset, f.Length)
		}
		return dropPack(f.ID)
	case "prepare_dir":
		// The folder an agent is going to, made if it's missing.
		var f struct {
			Dir    string
			Create bool
		}
		json.Unmarshal(params, &f)
		dir, created, err := h.prepareDir(f.Dir, f.Create)
		if err != nil {
			return nil, err
		}
		if p.Runtime != "" {
			rt, ok := runtimes[p.Runtime]
			if !ok {
				return nil, fmt.Errorf("unknown runtime %q", p.Runtime)
			}
			if rt.Version() == "" {
				return nil, fmt.Errorf("%s isn't installed on this machine", rt.Title())
			}
		}
		return map[string]any{"dir": dir, "created": created}, nil
	case "export_sessions", "session_key", "import_chunk", "import_sessions", "drop_import", "copy_sessions":
		// An agent's sessions, copied for a fork or a move (sessions.go).
		var f struct {
			ID, Runtime, Dir, From, Recipient, Data string
			Sessions                                []string
			Offset, Size                            int64
		}
		json.Unmarshal(params, &f)
		switch method {
		case "export_sessions":
			dir, err := h.sessionsDir(f.Dir)
			if err != nil {
				return nil, err
			}
			return exportSessions(f.ID, f.Runtime, dir, f.Recipient, f.Sessions)
		case "session_key":
			return sessionKey(f.ID)
		case "import_chunk":
			return importChunk(f.ID, f.Offset, f.Data)
		case "drop_import":
			return dropImport(f.ID)
		}
		dir, err := h.checkDir(f.Dir)
		if err != nil {
			return nil, err
		}
		if method == "import_sessions" {
			return importSessions(f.ID, f.Size, dir)
		}
		from, err := h.sessionsDir(f.From)
		if err != nil {
			return nil, err
		}
		return copySessions(f.Runtime, from, dir, f.Sessions)
	case "list_sessions":
		rt, ok := runtimes[p.Runtime]
		if !ok {
			return nil, fmt.Errorf("unknown runtime %q", p.Runtime)
		}
		dir, err := h.checkDir(p.Dir)
		if err != nil {
			return nil, err
		}
		sessions, _ := rt.Sessions(dir, 50)
		return sessions, nil
	}
	return nil, fmt.Errorf("unknown method %q", method)
}

type dirListing struct {
	Path   string   `json:"path"`
	Parent string   `json:"parent"` // "" at a root
	Roots  []string `json:"roots"`
	Dirs   []string `json:"dirs"` // names of the subfolders
}

func (h *host) listDir(path string) (dirListing, error) {
	if path == "" {
		path = h.cfg.Roots[0]
	}
	dir, err := h.checkDir(path)
	if err != nil {
		return dirListing{}, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return dirListing{}, err
	}
	l := dirListing{Path: dir, Roots: h.cfg.Roots, Dirs: []string{}}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if e.IsDir() {
			l.Dirs = append(l.Dirs, e.Name())
		} else if e.Type()&os.ModeSymlink != 0 {
			if fi, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && fi.IsDir() {
				l.Dirs = append(l.Dirs, e.Name())
			}
		}
	}
	if parent := filepath.Dir(dir); parent != dir {
		if _, err := h.checkDir(parent); err == nil {
			l.Parent = parent
		}
	}
	return l, nil
}

// checkDir resolves dir, which may start with ~, and makes sure it is a folder
// inside one of the roots.
func (h *host) checkDir(dir string) (string, error) {
	home, _ := os.UserHomeDir()
	if rest, ok := strings.CutPrefix(dir, "~"); ok && home != "" {
		dir = home + rest
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%s is not an absolute path", dir)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(dir))
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s is not a folder", dir)
	}
	for _, root := range h.cfg.Roots {
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if real == r || strings.HasPrefix(real, r+string(filepath.Separator)) {
			return real, nil
		}
	}
	return "", fmt.Errorf("%s is outside the folders this machine allows: %s", dir, strings.Join(h.cfg.Roots, ", "))
}

// writeMCPConfig writes the MCP configuration that gives an agent chit's tools,
// readable only by this user, and returns its path.
func (h *host) writeMCPConfig(cfg agentConfig) (string, error) {
	path := mcpConfigPath(cfg.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	hc := h.config()
	env := map[string]string{"CHIT_HUB": hc.Hub, "CHIT_AGENT_TOKEN": cfg.Token}
	if hc.AccessID != "" {
		env["CHIT_ACCESS_CLIENT_ID"] = hc.AccessID
		env["CHIT_ACCESS_CLIENT_SECRET"] = hc.AccessSecret
	}
	b, _ := json.MarshalIndent(map[string]any{
		"mcpServers": map[string]any{"chit": map[string]any{"type": "stdio", "command": h.chit, "args": []string{"mcp"}, "env": env}},
	}, "", "  ")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return "", err
	}
	return path, os.Chmod(path, 0o600)
}

// ---------- agents ----------

// An agent runs one chit agent's runtime process. Its operations run one at a
// time, in order, on its own goroutine; the runtime reports events directly.
type agent struct {
	h   *host
	id  string // never changes, so it's read without the lock
	ops chan func()

	mu        sync.Mutex
	cfg       agentConfig
	rt        Runtime
	proc      Process
	status    string // stopped, idle, working, approval or error
	session   string
	restart   bool // a setting changed that needs a new process
	idleTimer *time.Timer
	approvals map[string]map[string]any // outstanding, by the hub's ID, to send again after reconnecting
	live      *Live                     // what it's doing, last reported
	liveTimer bool                      // a report of it is on its way
	// The runtime's ID of each outstanding approval, by the hub's ID. A
	// runtime's IDs can repeat (Codex numbers its requests afresh in each
	// process), so the hub gets IDs of its own, which never do.
	approvalIDs map[string]string
	lastText    string // the last message sent, to send again if resuming fails
	pagesSent   string // the pages last reported, as JSON
	model       string // the model's full name, as the runtime last reported it
}

func newAgent(h *host, cfg agentConfig) *agent {
	a := &agent{h: h, id: cfg.ID, ops: make(chan func(), 256), cfg: cfg, rt: runtimes[cfg.Runtime], status: "stopped",
		approvals: map[string]map[string]any{}}
	if cfg.SessionID != nil {
		a.session = *cfg.SessionID
	}
	go func() {
		for op := range a.ops {
			op()
		}
	}()
	return a
}

func (a *agent) do(op func()) {
	select {
	case a.ops <- op:
	default:
		a.mu.Lock()
		name := a.cfg.Name
		a.mu.Unlock()
		log.Printf("agent %s: too many pending operations; dropping one", name)
	}
}

func (a *agent) report() {
	a.mu.Lock()
	msg := map[string]any{"type": "status", "agent": a.id, "status": a.status, "session_id": a.session, "model": a.model}
	a.mu.Unlock()
	a.h.send(msg)
}

func (a *agent) fail(err string) {
	a.mu.Lock()
	a.status = "error"
	session := a.session
	a.mu.Unlock()
	a.h.send(map[string]any{"type": "status", "agent": a.id, "status": "error", "session_id": session, "error": err})
}

// resync tells the hub this agent's state, after connecting or being added.
func (a *agent) resync() {
	a.report()
	a.reportPages(true)
	a.mu.Lock()
	var pending []map[string]any
	for _, ap := range a.approvals {
		pending = append(pending, ap)
	}
	a.mu.Unlock()
	for _, ap := range pending {
		a.h.send(ap)
	}
}

// Status, Output and Approval receive the runtime's events.

func (a *agent) Status(status, sessionID string) {
	a.mu.Lock()
	if sessionID != "" {
		a.session = sessionID
	}
	a.status = status
	stopNow := false
	// The process is stopped once it has been idle for a while. An agent
	// with background tasks still running isn't idle: stopping it would end
	// them. The idle timer starts again when they're done.
	if a.idleTimer != nil && status != "idle" {
		a.idleTimer.Stop()
	}
	if status == "idle" {
		a.approvals = map[string]map[string]any{}
		a.approvalIDs = map[string]string{}
		stopNow = a.restart
		if a.idleTimer != nil {
			a.idleTimer.Stop()
		}
		if a.h.idle > 0 {
			a.idleTimer = time.AfterFunc(a.h.idle, func() { a.do(a.stopIfIdle) })
		}
	}
	a.mu.Unlock()
	a.report()
	if status == "idle" || status == "background" {
		// A turn's end: its pages may have changed.
		go a.reportPages(false)
	}
	if stopNow {
		a.do(a.stopIfIdle)
	}
}

func (a *agent) Usage(u Usage) {
	msg := map[string]any{"type": "usage", "agent": a.id}
	if u.Context != nil {
		msg["context"] = u.Context
	}
	if len(u.Limits) > 0 {
		msg["limits"] = u.Limits
	}
	a.h.send(msg)
}

func (a *agent) Notice(kind, text string, until int64) {
	meta := map[string]any{"notice": kind}
	if until > 0 {
		meta["until"] = until
	}
	a.h.send(map[string]any{"type": "output", "agent": a.id, "kind": "notice", "text": text, "meta": meta})
}

// Live passes what the agent is doing on to the hub, at most every half
// second: subagents report progress often.
func (a *agent) Live(l Live) {
	a.mu.Lock()
	a.live = &l
	pending := a.liveTimer
	if !pending {
		a.liveTimer = true
	}
	a.mu.Unlock()
	if pending {
		return
	}
	time.AfterFunc(500*time.Millisecond, func() {
		a.mu.Lock()
		l := a.live
		a.liveTimer = false
		a.mu.Unlock()
		if l.Todos == nil {
			l.Todos = []Todo{}
		}
		if l.Tasks == nil {
			l.Tasks = []Task{}
		}
		a.h.send(map[string]any{"type": "live", "agent": a.id, "todos": l.Todos, "tasks": l.Tasks})
	})
}

func (a *agent) Undelivered(tag string) {
	a.h.send(map[string]any{"type": "undelivered", "agent": a.id, "tag": tag})
}

func (a *agent) Output(kind, text string) {
	a.h.send(map[string]any{"type": "output", "agent": a.id, "kind": kind, "text": text})
}

func (a *agent) Model(name string) {
	a.mu.Lock()
	a.model = name
	a.mu.Unlock()
	a.h.send(map[string]any{"type": "model", "agent": a.id, "model": name})
}

func (a *agent) Approval(r ApprovalRequest) {
	id := "ap-" + rand.Text()
	msg := map[string]any{"type": "approval", "agent": a.id, "id": id, "tool": r.Tool, "input": r.Input,
		"kind": cmp.Or(r.Kind, "tool"), "session": r.Session}
	if len(r.Questions) > 0 {
		msg["questions"] = r.Questions
	}
	if r.Plan != "" {
		msg["plan"] = r.Plan
	}
	if r.Async {
		// The hub answers these itself, with a message: nothing to keep.
		msg["async"] = true
		a.h.send(msg)
		return
	}
	a.mu.Lock()
	a.approvals[id] = msg
	if a.approvalIDs == nil {
		a.approvalIDs = map[string]string{}
	}
	a.approvalIDs[id] = r.ID
	a.mu.Unlock()
	a.h.send(msg)
}

// ensureRunning starts the agent's process if it has none.
//
// It runs only on the agent's own goroutine, so nothing else starts a process
// meanwhile, and it doesn't hold a.mu while the runtime starts: a runtime may
// report events (its session, its model) before Start returns.
func (a *agent) ensureRunning() (Process, error) {
	if a.h.closing.Load() {
		return nil, errors.New("chit host is restarting to update itself; send the message again in a moment")
	}
	a.mu.Lock()
	if a.proc != nil {
		select {
		case <-a.proc.Done():
			a.proc = nil
		default:
			p := a.proc
			a.mu.Unlock()
			return p, nil
		}
	}
	rt, cfg, session := a.rt, a.cfg, a.session
	a.mu.Unlock()
	if rt == nil {
		return nil, fmt.Errorf("this machine can't run %s agents (it has %s)", cfg.Runtime, runtimeNames())
	}
	// A new process runs the runtime as installed now, perhaps upgraded.
	go a.h.checkRuntimes()
	dir, err := a.h.checkDir(cfg.Dir)
	if err != nil {
		return nil, err
	}
	mcp, err := a.h.writeMCPConfig(cfg)
	if err != nil {
		return nil, err
	}
	attach, _ := attachDir(cfg.ID)
	instructions := strings.TrimSpace(cfg.Instructions + "\n" + docsNote + "\n" + pagesNote(pagesFolder(dir)))
	spec := AgentSpec{ID: cfg.ID, Name: cfg.Name, Dir: dir, SessionID: session,
		Instructions: instructions, Settings: cfg.Settings, MCPConfig: mcp, AttachDir: attach}
	p, err := rt.Start(spec, a)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.proc, a.restart = p, false
	if a.status != "working" && a.status != "approval" {
		a.status = "idle"
	}
	a.mu.Unlock()
	go a.watch(p)
	return p, nil
}

// watch notices when a process ends.
func (a *agent) watch(p Process) {
	<-p.Done()
	a.mu.Lock()
	if a.proc != p {
		a.mu.Unlock()
		return // stopped on purpose
	}
	a.proc = nil
	busy := a.status == "working" || a.status == "approval"
	errText, text := p.Err(), a.lastText
	a.mu.Unlock()
	if strings.Contains(errText, "No conversation found") {
		// The session to resume doesn't exist on this machine: start afresh.
		a.mu.Lock()
		old := a.session
		a.session = ""
		a.mu.Unlock()
		a.Output("error", fmt.Sprintf("Session %s wasn't found on this machine, so this agent starts a new session.", old))
		if busy && text != "" {
			a.do(func() { a.deliver(text, false, "", nil) })
			return
		}
	}
	if errText != "" && busy {
		a.fail("The agent's process ended: " + truncate(errText, 2000))
		return
	}
	a.mu.Lock()
	a.status = "stopped"
	a.mu.Unlock()
	a.report()
}

// deliver gives the agent messages. With steer, they go into the turn under
// way; if there's none, or it doesn't take them, the hub is told, by tag, and
// they wait for the next turn, which the hub starts.
func (a *agent) deliver(text string, steer bool, tag string, images []string) {
	// Only the agent's own attachments, whatever path the hub names.
	var ok []string
	for _, path := range images {
		if inAttachDir(a.id, path) {
			ok = append(ok, path)
		}
	}
	images = ok
	if steer {
		a.mu.Lock()
		p := a.proc
		running := p != nil && (a.status == "working" || a.status == "approval")
		a.mu.Unlock()
		if !running || p.Steer(text, tag, images) != nil {
			a.Undelivered(tag)
		}
		return
	}
	p, err := a.ensureRunning()
	if err != nil {
		a.fail(err.Error())
		return
	}
	a.mu.Lock()
	if a.idleTimer != nil {
		a.idleTimer.Stop()
	}
	a.lastText = text
	a.status = "working"
	a.mu.Unlock()
	a.report()
	if err := p.Send(text, images); err != nil {
		a.fail("couldn't send to the agent: " + err.Error())
	}
}

func (a *agent) action(name string) {
	switch name {
	case "start":
		if _, err := a.ensureRunning(); err != nil {
			a.fail(err.Error())
			return
		}
		a.report()
	case "stop":
		a.stopProcess()
	case "new_session":
		a.stopProcess()
		a.mu.Lock()
		a.session = ""
		a.mu.Unlock()
		a.report()
	case "interrupt":
		a.mu.Lock()
		p := a.proc
		a.mu.Unlock()
		if p != nil {
			if err := p.Interrupt(); err != nil {
				a.Output("error", "Couldn't interrupt: "+err.Error())
			}
		}
	}
}

func (a *agent) answer(id string, ans Answer) {
	a.mu.Lock()
	p := a.proc
	rid, ok := a.approvalIDs[id]
	delete(a.approvals, id)
	delete(a.approvalIDs, id)
	a.mu.Unlock()
	if !ok {
		return // a request of a process that has since ended
	}
	if p != nil {
		if err := p.Answer(rid, ans); err != nil {
			a.Output("error", "Couldn't pass on the answer: "+err.Error())
		}
	}
}

// update applies a changed configuration: live settings at once, anything
// else by restarting the process between turns, in the same session.
func (a *agent) update(cfg agentConfig) {
	a.mu.Lock()
	old := a.cfg
	a.cfg = cfg
	a.rt = runtimes[cfg.Runtime]
	p := a.proc
	if p == nil && cfg.SessionID != nil {
		a.session = *cfg.SessionID
	}
	restart := old.Dir != cfg.Dir || old.Instructions != cfg.Instructions || old.Token != cfg.Token || old.Runtime != cfg.Runtime
	if old.Dir != cfg.Dir {
		go a.reportPages(true) // a new folder, with pages of its own
	}
	live := map[string]string{}
	if a.rt != nil {
		for _, s := range a.rt.Settings() {
			if old.Settings[s.Key] == cfg.Settings[s.Key] {
				continue
			}
			if s.Live {
				live[s.Key] = cfg.Settings[s.Key]
			} else {
				restart = true
			}
		}
	}
	a.mu.Unlock()
	if p != nil {
		for k, v := range live {
			if err := p.SetLive(k, v); err != nil {
				log.Printf("agent %s: setting %s live failed (%v); restarting it instead", cfg.Name, k, err)
				restart = true
			}
		}
	}
	if restart && p != nil {
		a.mu.Lock()
		a.restart = true
		a.mu.Unlock()
		a.stopIfIdle()
	}
}

// restartProcess restarts the agent's process, if it runs: now if it's idle,
// or else when its turn ends. The next message starts it again.
func (a *agent) restartProcess() {
	a.mu.Lock()
	running := a.proc != nil
	a.restart = a.restart || running
	a.mu.Unlock()
	if running {
		a.stopIfIdle()
	}
}

func (a *agent) stopIfIdle() {
	a.mu.Lock()
	idle := a.status == "idle"
	a.mu.Unlock()
	if idle {
		a.stopProcess()
	}
}

func (a *agent) stopProcess() {
	a.mu.Lock()
	p := a.proc
	a.proc = nil
	if a.idleTimer != nil {
		a.idleTimer.Stop()
	}
	a.mu.Unlock()
	if p != nil {
		p.Stop()
	}
	a.mu.Lock()
	a.status = "stopped"
	a.approvals = map[string]map[string]any{}
	a.approvalIDs = map[string]string{}
	a.mu.Unlock()
	a.report()
}

func (a *agent) remove() {
	a.stopProcess()
	os.Remove(mcpConfigPath(a.id))
	if dir, err := attachDir(a.id); err == nil {
		os.RemoveAll(dir)
	}
}

// pagesDir is the agent's pages folder, in its working directory.
func (a *agent) pagesDir() (string, error) {
	a.mu.Lock()
	dir := a.cfg.Dir
	a.mu.Unlock()
	real, err := a.h.checkDir(dir)
	if err != nil {
		return "", err
	}
	return pagesFolder(real), nil
}

// reportPages tells the hub the agent's pages, if they changed since it last
// did (or always, with force).
func (a *agent) reportPages(force bool) {
	dir, err := a.pagesDir()
	if err != nil {
		return
	}
	pages, _, err := listPages(dir)
	if err != nil {
		return
	}
	b, _ := json.Marshal(pages)
	a.mu.Lock()
	same := string(b) == a.pagesSent
	a.pagesSent = string(b)
	a.mu.Unlock()
	if same && !force {
		return
	}
	a.h.send(map[string]any{"type": "pages", "agent": a.id, "pages": pages})
}

// mcpConfigPath is where an agent's MCP configuration goes: a private,
// per-user runtime folder, since it holds the agent's token.
func mcpConfigPath(agentID string) string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("chit-%d", os.Getuid()))
	}
	return filepath.Join(dir, "chit", "mcp-"+agentID+".json")
}

// probeLimits reports to the hub, for each runtime installed here, the
// account it's signed in to and its usage limits. Asked again within a
// minute, it does nothing: the answer would be the same.
func (h *host) probeLimits() {
	h.mu.Lock()
	// At most every 10 seconds, however often it's asked (by connecting, or
	// the human's Refresh).
	if time.Since(h.limitsProbed) < 10*time.Second {
		h.mu.Unlock()
		return
	}
	h.limitsProbed = time.Now()
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, rt := range runtimes {
		p, ok := rt.(LimitsProber)
		if !ok || rt.Version() == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := p.ProbeLimits(context.Background())
			if err != nil || (l.Account == "" && len(l.Limits) == 0) {
				return
			}
			h.send(map[string]any{"type": "limits", "runtime": l.Runtime, "account": l.Account, "plan": l.Plan, "limits": l.Limits})
		}()
	}
	wg.Wait()
}

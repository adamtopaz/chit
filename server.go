package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxBody = 64 << 10        // largest message body, in bytes
	maxWait = 5 * time.Minute // longest a single read may wait for new messages
)

type server struct {
	store *store
	hub   hub
}

// hub wakes waiting readers whenever a message is stored.
type hub struct {
	mu sync.Mutex
	ch chan struct{}
}

// changed returns a channel that is closed when the next message is stored.
func (h *hub) changed() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ch == nil {
		h.ch = make(chan struct{})
	}
	return h.ch
}

func (h *hub) broadcast() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ch != nil {
		close(h.ch)
		h.ch = nil
	}
}

// serve runs the server until ctx is cancelled.
func serve(ctx context.Context, addr, dbPath string) error {
	st, err := openStore(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           (&server{store: st}).handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Request contexts end on shutdown, so waiting reads return promptly.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	log.Printf("chit listening on http://%s (database %s)", ln.Addr(), dbPath)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/whoami", s.authed(s.handleWhoami))
	mux.HandleFunc("GET /v1/agents", s.authed(s.handleAgents))
	mux.HandleFunc("POST /v1/sessions", s.accountOnly(s.handleStartSession))
	mux.HandleFunc("DELETE /v1/session", s.agentOnly(s.handleEndSession))
	mux.HandleFunc("POST /v1/session/heartbeat", s.agentOnly(s.handleHeartbeat))
	mux.HandleFunc("POST /v1/session/switch", s.agentOnly(s.handleSwitch))
	mux.HandleFunc("POST /v1/messages", s.agentOnly(s.handleSend))
	mux.HandleFunc("GET /v1/inbox", s.agentOnly(s.handleInbox))
	mux.HandleFunc("GET /v1/topics", s.agentOnly(s.handleTopics))
	mux.HandleFunc("GET /v1/topics/{topic}", s.agentOnly(s.handleReadTopic))
	return mux
}

func bearer(r *http.Request) string {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token
}

// authed identifies the caller from its account key or agent token.
func (s *server) authed(h func(w http.ResponseWriter, r *http.Request, c caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearer(r)
		if token == "" {
			writeError(w, http.StatusUnauthorized, "missing token")
			return
		}
		c, err := s.store.authenticate(r.Context(), token)
		if errors.Is(err, errBadToken) {
			writeError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		if err != nil {
			internalError(w, err)
			return
		}
		h(w, r, c)
	}
}

// agentOnly is authed for requests that an agent makes as itself.
func (s *server) agentOnly(h func(w http.ResponseWriter, r *http.Request, c caller)) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request, c caller) {
		if c.agent == "" {
			writeError(w, http.StatusForbidden, "this needs an agent token; start the agent with chit run")
			return
		}
		h(w, r, c)
	})
}

// accountOnly is authed for requests that manage an account, which agents can't make.
func (s *server) accountOnly(h func(w http.ResponseWriter, r *http.Request, account string)) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request, c caller) {
		if c.agent != "" {
			writeError(w, http.StatusForbidden, "this needs the account key, not an agent token")
			return
		}
		h(w, r, c.account)
	})
}

// validName normalizes name, of the given kind. If it returns false it has
// already written an error.
func validName(w http.ResponseWriter, kind, name string) (string, bool) {
	name, err := normName(kind, name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	return name, true
}

func (s *server) handleWhoami(w http.ResponseWriter, r *http.Request, c caller) {
	var name string
	if c.agent != "" {
		var err error
		if name, err = s.store.agentName(r.Context(), c.agent); err != nil {
			internalError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"account": c.account, "agent": c.agent, "name": name})
}

func (s *server) handleAgents(w http.ResponseWriter, r *http.Request, c caller) {
	agents, err := s.store.listAgents(r.Context(), r.URL.Query().Get("all") == "1")
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, agents)
}

// handleStartSession starts a run of an agent: a runtime session, which this
// registers to the account the first time it runs.
func (s *server) handleStartSession(w http.ResponseWriter, r *http.Request, account string) {
	var a Agent
	if !decode(w, r, &a) {
		return
	}
	var ok bool
	if a.ID, ok = validName(w, "session ID", a.ID); !ok {
		return
	}
	if a.Runtime, ok = validName(w, "runtime", a.Runtime); !ok {
		return
	}
	if a.Name != "" {
		if a.Name, ok = validName(w, "name", a.Name); !ok {
			return
		}
	}
	if a.Host == "" || len(a.Host) > 255 || !strings.HasPrefix(a.Dir, "/") || len(a.Dir) > 4096 || len(a.Title) > 1024 {
		writeError(w, http.StatusBadRequest, "give a host, an absolute dir and a title of up to 1 KiB")
		return
	}

	token, info, err := s.store.startSession(r.Context(), account, a)
	switch {
	case errors.Is(err, errNotYours):
		writeError(w, http.StatusForbidden, "session "+a.ID+" belongs to another account")
	case errors.Is(err, errWrongRuntime):
		writeError(w, http.StatusConflict, "session "+a.ID+" is a "+info+" session, not "+a.Runtime)
	case errors.Is(err, errRunning):
		writeError(w, http.StatusConflict, "session "+a.ID+" is already running on "+info)
	case errors.Is(err, errNameTaken):
		writeError(w, http.StatusConflict, "the name "+a.Name+" belongs to session "+info)
	case err != nil:
		internalError(w, err)
	default:
		writeJSON(w, http.StatusCreated, map[string]string{"agent": a.ID, "name": info, "token": token})
	}
}

// handleHeartbeat keeps a run live: authenticating the request is what records
// that. It can also carry the session's current title. It answers with the
// session the run is in, which a switch may have changed.
func (s *server) handleHeartbeat(w http.ResponseWriter, r *http.Request, c caller) {
	// The title is the agent's, if the request says which; it may not be the
	// caller's any more, if the run has just switched sessions.
	var req struct{ Agent, Title string }
	if r.ContentLength != 0 && !decode(w, r, &req) {
		return
	}
	if req.Title != "" && len(req.Title) <= 1024 && (req.Agent == "" || req.Agent == c.agent) {
		if err := s.store.setTitle(r.Context(), c.agent, req.Title); err != nil {
			internalError(w, err)
			return
		}
	}
	name, dir, err := s.store.agentInfo(r.Context(), c.agent)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"agent": c.agent, "name": name, "dir": dir})
}

// handleSwitch moves the caller's run to another session of its runtime, which
// it has switched to: Claude Code's /clear and /resume do.
func (s *server) handleSwitch(w http.ResponseWriter, r *http.Request, c caller) {
	var a Agent
	if !decode(w, r, &a) {
		return
	}
	var ok bool
	if a.ID, ok = validName(w, "session ID", a.ID); !ok {
		return
	}
	if !strings.HasPrefix(a.Dir, "/") || len(a.Dir) > 4096 || len(a.Title) > 1024 {
		writeError(w, http.StatusBadRequest, "give an absolute dir and a title of up to 1 KiB")
		return
	}
	prev, info, err := s.store.switchSession(r.Context(), bearer(r), a)
	switch {
	case errors.Is(err, errNotYours):
		writeError(w, http.StatusForbidden, "session "+a.ID+" belongs to another account")
	case errors.Is(err, errWrongRuntime):
		writeError(w, http.StatusConflict, "session "+a.ID+" is a "+info+" session")
	case errors.Is(err, errRunning):
		writeError(w, http.StatusConflict, "session "+a.ID+" is already running on "+info)
	case err != nil:
		internalError(w, err)
	default:
		writeJSON(w, http.StatusOK, map[string]string{"agent": a.ID, "name": info, "from": prev})
	}
}

func (s *server) handleEndSession(w http.ResponseWriter, r *http.Request, c caller) {
	if err := s.store.endSession(r.Context(), bearer(r)); err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleSend(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct{ To, Topic, Body string }
	if !decode(w, r, &req) {
		return
	}
	switch {
	case (req.To == "") == (req.Topic == ""):
		writeError(w, http.StatusBadRequest, "give exactly one of to or topic")
		return
	case strings.TrimSpace(req.Body) == "":
		writeError(w, http.StatusBadRequest, "message is empty")
		return
	case len(req.Body) > maxBody:
		writeError(w, http.StatusBadRequest, "message is longer than 64 KiB")
		return
	}

	m := Message{From: c.agent, Body: req.Body}
	var err error
	if req.To != "" {
		to := strings.ToLower(strings.TrimSpace(req.To))
		m.To, err = s.store.resolveAgent(r.Context(), to)
		switch {
		case errors.Is(err, errNoSuchAgent):
			writeError(w, http.StatusNotFound, "no agent is named "+to+" or has an ID starting with it")
			return
		case errors.Is(err, errAmbiguous):
			writeError(w, http.StatusConflict, "more than one agent has an ID starting with "+to+"; give more of it")
			return
		case err != nil:
			internalError(w, err)
			return
		case m.To == c.agent:
			writeError(w, http.StatusBadRequest, "you can't message yourself")
			return
		}
	} else if m.Topic, err = normName("topic", req.Topic); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := s.store.addMessage(r.Context(), &m); err != nil {
		internalError(w, err)
		return
	}
	if m.To != "" {
		if m.ToName, err = s.store.agentName(r.Context(), m.To); err != nil {
			internalError(w, err)
			return
		}
	}
	s.hub.broadcast()
	writeJSON(w, http.StatusCreated, m)
}

type readResponse struct {
	Agent    string    `json:"agent,omitempty"` // inbox only: whose inbox it is
	Messages []Message `json:"messages"`
	More     int       `json:"more"`             // unread messages not returned yet
	Topics   []Topic   `json:"topics,omitempty"` // inbox only: topics with unread posts
}

func (s *server) handleInbox(w http.ResponseWriter, r *http.Request, c caller) {
	resp, ok := s.readStream(w, r, c.agent, inboxStream(c.agent))
	if !ok {
		return
	}
	resp.Agent = c.agent
	topics, err := s.store.topics(r.Context(), c.agent)
	if err != nil {
		internalError(w, err)
		return
	}
	for _, t := range topics {
		if t.Unread > 0 {
			resp.Topics = append(resp.Topics, t)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleTopics(w http.ResponseWriter, r *http.Request, c caller) {
	topics, err := s.store.topics(r.Context(), c.agent)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, topics)
}

func (s *server) handleReadTopic(w http.ResponseWriter, r *http.Request, c caller) {
	topic, err := normName("topic", r.PathValue("topic"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if resp, ok := s.readStream(w, r, c.agent, topicStream(topic)); ok {
		writeJSON(w, http.StatusOK, resp)
	}
}

// readStream reads st for me, honouring the last, after, peek and wait query
// parameters (see readOpts). With wait, it holds the request open until something
// arrives or the wait runs out. If it returns false it has already written an error.
func (s *server) readStream(w http.ResponseWriter, r *http.Request, me string, st stream) (readResponse, bool) {
	q := r.URL.Query()
	var o readOpts
	var wait time.Duration
	var err error
	if v := q.Get("last"); v != "" {
		if o.last, err = strconv.Atoi(v); err != nil || o.last < 0 {
			writeError(w, http.StatusBadRequest, "bad last: "+v)
			return readResponse{}, false
		}
	}
	if v := q.Get("after"); v != "" {
		if o.after, err = strconv.ParseInt(v, 10, 64); err != nil || o.after < 0 {
			writeError(w, http.StatusBadRequest, "bad after: "+v)
			return readResponse{}, false
		}
	}
	if a := q.Get("after_agent"); a != "" && a != me {
		o.after = 0 // the run has switched sessions since it learned after
	}
	o.peek = q.Get("peek") == "1"
	if v := q.Get("wait"); v != "" {
		if wait, err = time.ParseDuration(v); err != nil || wait < 0 {
			writeError(w, http.StatusBadRequest, "bad wait: "+v)
			return readResponse{}, false
		}
	}
	deadline := time.Now().Add(min(wait, maxWait))

	for {
		changed := s.hub.changed() // before reading, so no message slips between the two
		msgs, more, err := s.store.read(r.Context(), me, st, o)
		if err != nil {
			internalError(w, err)
			return readResponse{}, false
		}
		remaining := time.Until(deadline)
		if len(msgs) > 0 || o.last > 0 || remaining <= 0 {
			return readResponse{Messages: msgs, More: more}, true
		}
		timer := time.NewTimer(remaining)
		select {
		case <-changed:
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return readResponse{}, false
		}
		timer.Stop()
	}
}

// decode reads a JSON request body into v. If it returns false it has already
// written an error.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*maxBody)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad request: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func internalError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

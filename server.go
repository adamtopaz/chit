package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	mux.HandleFunc("POST /v1/agents", s.accountOnly(s.handleAddAgent))
	mux.HandleFunc("DELETE /v1/agents/{agent}", s.accountOnly(s.handleRemoveAgent))
	mux.HandleFunc("POST /v1/sessions", s.accountOnly(s.handleStartSession))
	mux.HandleFunc("DELETE /v1/session", s.agentOnly(s.handleEndSession))
	mux.HandleFunc("POST /v1/session/heartbeat", s.agentOnly(s.handleHeartbeat))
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
	writeJSON(w, http.StatusOK, map[string]string{"account": c.account, "agent": c.agent})
}

func (s *server) handleAgents(w http.ResponseWriter, r *http.Request, c caller) {
	agents, err := s.store.listAgents(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, agents)
}

func (s *server) handleAddAgent(w http.ResponseWriter, r *http.Request, account string) {
	var req struct{ Name string }
	if !decode(w, r, &req) {
		return
	}
	agent, ok := validName(w, "agent", req.Name)
	if !ok {
		return
	}
	err := s.store.addAgent(r.Context(), account, agent)
	if errors.Is(err, errAgentExists) {
		writeError(w, http.StatusConflict, agent+" already exists")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"name": agent})
}

func (s *server) handleRemoveAgent(w http.ResponseWriter, r *http.Request, account string) {
	agent, ok := validName(w, "agent", r.PathValue("agent"))
	if !ok {
		return
	}
	err := s.store.removeAgent(r.Context(), account, agent)
	if errors.Is(err, errNoSuchAgent) {
		writeError(w, http.StatusNotFound, "your account has no agent named "+agent)
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": agent})
}

// handleStartSession starts a run of an agent. The request carries the binding
// to give the agent if it has none yet, or if new is set: chit run makes up a
// session ID for it every time, and uses the one that comes back.
func (s *server) handleStartSession(w http.ResponseWriter, r *http.Request, account string) {
	var req struct {
		Agent string `json:"agent"`
		Binding
		New bool `json:"new"`
	}
	if !decode(w, r, &req) {
		return
	}
	agent, ok := validName(w, "agent", req.Agent)
	if !ok {
		return
	}
	if req.Runtime != "" && !nameRE.MatchString(req.Runtime) {
		writeError(w, http.StatusBadRequest, "invalid runtime "+strconv.Quote(req.Runtime))
		return
	}
	if !sessionIDRE.MatchString(req.SessionID) || req.Host == "" || len(req.Host) > 255 ||
		!strings.HasPrefix(req.Dir, "/") || len(req.Dir) > 4096 {
		writeError(w, http.StatusBadRequest, "give a session_id, a host and an absolute dir")
		return
	}

	token, b, err := s.store.startSession(r.Context(), account, agent, req.Binding, req.New)
	switch {
	case errors.Is(err, errNoSuchAgent):
		writeError(w, http.StatusNotFound, "your account has no agent named "+agent+"; create it with chit agent add")
	case errors.Is(err, errRunning):
		writeError(w, http.StatusConflict, agent+" is already running on "+b.Host)
	case errors.Is(err, errUnbound):
		writeError(w, http.StatusBadRequest, agent+" has no session yet; start one with chit run "+agent+" RUNTIME")
	case errors.Is(err, errWrongRuntime):
		writeError(w, http.StatusConflict, fmt.Sprintf("%s runs %s, not %s; chit run --new %s %s starts a new session",
			agent, b.Runtime, req.Runtime, agent, req.Runtime))
	case errors.Is(err, errWrongHost):
		writeError(w, http.StatusConflict, fmt.Sprintf("%s's %s session is on %s; run it there, or start a new session here with chit run --new %s",
			agent, b.Runtime, b.Host, agent))
	case err != nil:
		internalError(w, err)
	default:
		writeJSON(w, http.StatusCreated, struct {
			Agent string `json:"agent"`
			Token string `json:"token"`
			Binding
		}{agent, token, b})
	}
}

// handleHeartbeat does nothing: chit run calls it to keep its run live, and
// authenticating the request is what records that.
func (s *server) handleHeartbeat(w http.ResponseWriter, r *http.Request, c caller) {
	w.WriteHeader(http.StatusNoContent)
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
		if m.To, err = normName("agent", req.To); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if m.To == c.agent {
			writeError(w, http.StatusBadRequest, "you can't message yourself")
			return
		}
		ok, err := s.store.agentExists(r.Context(), m.To)
		if err != nil {
			internalError(w, err)
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "no agent named "+m.To)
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
	s.hub.broadcast()
	writeJSON(w, http.StatusCreated, m)
}

type readResponse struct {
	Messages []Message `json:"messages"`
	More     int       `json:"more"`             // unread messages not returned yet
	Topics   []Topic   `json:"topics,omitempty"` // inbox only: topics with unread posts
}

func (s *server) handleInbox(w http.ResponseWriter, r *http.Request, c caller) {
	resp, ok := s.readStream(w, r, c.agent, inboxStream(c.agent))
	if !ok {
		return
	}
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

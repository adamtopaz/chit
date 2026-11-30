package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testEnv struct {
	t     *testing.T
	url   string
	store *store
}

func newTestEnv(t *testing.T) *testEnv {
	st, err := openStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&server{store: st}).handler())
	t.Cleanup(func() { ts.Close(); st.Close() })
	return &testEnv{t: t, url: ts.URL, store: st}
}

// account creates an account and returns a client that uses its key.
func (e *testEnv) account(name string) *client {
	key, err := e.store.addAccount(context.Background(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return &client{url: e.url, token: key}
}

// agent starts a run of session id in acct, registering it if it's new, and
// returns a client with the run's token.
func (e *testEnv) agent(acct *client, id string) *client {
	r, err := e.run(acct, map[string]any{"id": id})
	if err != nil {
		e.t.Fatal(err)
	}
	return &client{url: e.url, token: r.Token}
}

type runResponse struct{ Agent, Name, Token string }

// run starts a run with req, which defaults to a claude session on host
// "laptop" in /work.
func (e *testEnv) run(acct *client, req map[string]any) (runResponse, error) {
	for k, v := range map[string]any{"runtime": "claude", "host": "laptop", "dir": "/work"} {
		if _, ok := req[k]; !ok {
			req[k] = v
		}
	}
	var r runResponse
	err := acct.do(context.Background(), "POST", "/v1/sessions", req, &r)
	return r, err
}

// end ends the run that c has the token of.
func end(t *testing.T, c *client) {
	t.Helper()
	if err := c.do(context.Background(), "DELETE", "/v1/session", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func send(t *testing.T, c *client, to, topic, body string) {
	t.Helper()
	req := map[string]string{"to": to, "topic": topic, "body": body}
	if err := c.do(context.Background(), "POST", "/v1/messages", req, nil); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, c *client, path string, last int) readResponse {
	t.Helper()
	resp, err := c.read(context.Background(), path, readOpts{last: last}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func bodies(msgs []Message) string {
	var b []string
	for _, m := range msgs {
		b = append(b, m.From+":"+m.Body)
	}
	return strings.Join(b, ",")
}

func whoami(c *client) (string, error) {
	var who struct{ Account, Agent string }
	err := c.do(context.Background(), "GET", "/v1/whoami", nil, &who)
	return who.Account + "/" + who.Agent, err
}

// status returns the HTTP status of an error from client.do, 0 for no error,
// or -1 for another error.
func status(err error) int {
	var he *httpError
	if errors.As(err, &he) {
		return he.status
	}
	if err != nil {
		return -1
	}
	return 0
}

func listAgents(t *testing.T, c *client, all bool) map[string]Agent {
	t.Helper()
	path := "/v1/agents"
	if all {
		path += "?all=1"
	}
	var agents []Agent
	if err := c.do(context.Background(), "GET", path, nil, &agents); err != nil {
		t.Fatal(err)
	}
	m := map[string]Agent{}
	for _, a := range agents {
		m[a.ID] = a
	}
	return m
}

func TestNormName(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"builder", "builder"},
		{" Team.Codex ", "team.codex"},
		{"53402871-d897-4ae0-a3e8-aade9a0039c3", "53402871-d897-4ae0-a3e8-aade9a0039c3"},
		{"bad name", ""},
		{".x", ""},
		{"", ""},
	} {
		got, err := normName("agent", tc.name)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("normName(%q) = %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestDirectMessages(t *testing.T) {
	e := newTestEnv(t)
	acme := e.account("acme")
	alice, bob := e.agent(acme, "alice"), e.agent(acme, "bob")

	send(t, alice, "bob", "", "hi bob")
	send(t, alice, "BOB", "", "again")
	if got := bodies(read(t, bob, "/v1/inbox", 0).Messages); got != "alice:hi bob,alice:again" {
		t.Errorf("bob's inbox = %q", got)
	}
	if got := read(t, bob, "/v1/inbox", 0).Messages; len(got) != 0 {
		t.Errorf("messages weren't marked read: %v", got)
	}
	if got := read(t, alice, "/v1/inbox", 0).Messages; len(got) != 0 {
		t.Errorf("alice got her own messages: %v", got)
	}
	if got := bodies(read(t, bob, "/v1/inbox", 1).Messages); got != "alice:again" {
		t.Errorf("--last 1 = %q", got)
	}
}

func TestSendErrors(t *testing.T) {
	e := newTestEnv(t)
	alice := e.agent(e.account("acme"), "alice")
	ctx := context.Background()
	for _, req := range []map[string]string{
		{"to": "nobody", "body": "x"},
		{"to": "alice", "body": "x"},
		{"to": "bad name", "body": "x"},
		{"topic": "t", "body": "  "},
		{"to": "alice", "topic": "t", "body": "x"},
	} {
		if err := alice.do(ctx, "POST", "/v1/messages", req, nil); err == nil {
			t.Errorf("send %v succeeded", req)
		}
	}
}

// TestAddressing checks that a message can go to an agent's name, its ID, or a
// prefix of its ID that no other ID shares, and that the sender's name and the
// recipient's come back with messages.
func TestAddressing(t *testing.T) {
	e := newTestEnv(t)
	acme := e.account("acme")
	const reviewer, other = "53402871-d897-4ae0-a3e8-aade9a0039c3", "5340aaaa-0000-4000-8000-000000000000"
	r, err := e.run(acme, map[string]any{"id": reviewer, "name": "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	rev := &client{url: e.url, token: r.Token}
	alice := e.agent(acme, "alice")
	e.agent(acme, other)

	for _, to := range []string{"reviewer", reviewer, "53402871", "534028"} {
		var m Message
		if err := alice.do(context.Background(), "POST", "/v1/messages", map[string]string{"to": to, "body": to}, &m); err != nil {
			t.Errorf("send to %s: %v", to, err)
		} else if m.To != reviewer || m.ToName != "reviewer" {
			t.Errorf("send to %s went to %s (%s)", to, m.To, m.ToName)
		}
	}
	for _, to := range []string{"5340", "534"} {
		if err := alice.do(context.Background(), "POST", "/v1/messages", map[string]string{"to": to, "body": "x"}, nil); err == nil {
			t.Errorf("send to %s, which is ambiguous or too short, succeeded", to)
		}
	}
	send(t, rev, "alice", "", "from reviewer")
	if got := read(t, alice, "/v1/inbox", 0).Messages; len(got) != 1 || got[0].FromName != "reviewer" {
		t.Errorf("alice's inbox = %+v, want one message from reviewer", got)
	}
}

func TestAccounts(t *testing.T) {
	e := newTestEnv(t)
	acme, eve := e.account("acme"), e.account("eve")
	bob := e.agent(acme, "bob")
	carol := e.agent(eve, "carol")

	// Agents in different accounts can message each other.
	send(t, carol, "bob", "", "hello from eve")
	if got := bodies(read(t, bob, "/v1/inbox", 0).Messages); got != "carol:hello from eve" {
		t.Errorf("bob's inbox = %q", got)
	}

	// An account can't run another account's session, even once it has stopped.
	end(t, bob)
	if _, err := e.run(eve, map[string]any{"id": "bob"}); status(err) != 403 {
		t.Errorf("eve running acme's session: %v", err)
	}
	if _, err := e.run(acme, map[string]any{"id": "bad id"}); status(err) != 400 {
		t.Errorf("running a session with a bad ID: %v", err)
	}
}

func TestRuns(t *testing.T) {
	e := newTestEnv(t)
	acme := e.account("acme")

	// The first run registers the session, with its name and title.
	first, err := e.run(acme, map[string]any{"id": "s1", "name": "Reviewer", "title": "Review PR 42"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Agent != "s1" || first.Name != "reviewer" {
		t.Errorf("first run = %+v", first)
	}
	a := listAgents(t, acme, false)["s1"]
	if !a.Running || a.Name != "reviewer" || a.Title != "Review PR 42" || a.Host != "laptop" || a.Dir != "/work" {
		t.Errorf("agents list says %+v", a)
	}

	// Only one run at a time.
	if _, err := e.run(acme, map[string]any{"id": "s1"}); status(err) != 409 {
		t.Errorf("second run while the first is live: %v", err)
	}
	end(t, &client{url: e.url, token: first.Token})
	if listAgents(t, acme, false)["s1"].Running {
		t.Error("agent still running after its run ended")
	}

	// Later runs keep the name and title unless they give new ones.
	next, err := e.run(acme, map[string]any{"id": "s1", "host": "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	if a := listAgents(t, acme, false)["s1"]; next.Name != "reviewer" || a.Title != "Review PR 42" || a.Host != "desktop" {
		t.Errorf("resumed run = %+v, agent = %+v", next, a)
	}

	// A heartbeat can carry a new title.
	nextC := &client{url: e.url, token: next.Token}
	var beat struct{ Agent, Name string }
	if err := nextC.do(context.Background(), "POST", "/v1/session/heartbeat", map[string]string{"agent": "s1", "title": "Merged"}, &beat); err != nil {
		t.Errorf("heartbeat: %v", err)
	}
	if beat.Agent != "s1" || beat.Name != "reviewer" {
		t.Errorf("heartbeat said %+v", beat)
	}
	if err := nextC.do(context.Background(), "POST", "/v1/session/heartbeat", map[string]string{"agent": "s0", "title": "Wrong"}, nil); err != nil {
		t.Errorf("heartbeat with another session's title: %v", err)
	}
	if err := nextC.do(context.Background(), "POST", "/v1/session/heartbeat", nil, nil); err != nil {
		t.Errorf("heartbeat without a title: %v", err)
	}
	if a := listAgents(t, acme, false)["s1"]; a.Title != "Merged" {
		t.Errorf("title after heartbeat = %q", a.Title)
	}

	// A run that stops heartbeating is replaced, and its token revoked.
	if _, err := e.store.db.Exec(`UPDATE tokens SET last_used = ?`, time.Now().Add(-2*runLease).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if listAgents(t, acme, false)["s1"].Running {
		t.Error("a quiet run still counts as running")
	}
	if _, err := e.run(acme, map[string]any{"id": "s1", "runtime": "codex"}); status(err) != 409 {
		t.Errorf("run with another runtime: %v", err)
	}
	third := e.agent(acme, "s1")
	if _, err := whoami(nextC); err == nil {
		t.Error("the quiet run's token still works")
	}
	end(t, third)

	// Names are unique.
	if _, err := e.run(acme, map[string]any{"id": "s2", "name": "reviewer"}); status(err) != 409 {
		t.Errorf("taking another session's name: %v", err)
	}

	// Agents not seen for a week are listed only with all.
	if _, err := e.store.db.Exec(`UPDATE agents SET last_seen = ?`, time.Now().Add(-2*recentAgents).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, ok := listAgents(t, acme, false)["s1"]; ok {
		t.Error("an agent not seen for two weeks is listed")
	}
	if _, ok := listAgents(t, acme, true)["s1"]; !ok {
		t.Error("an agent not seen for two weeks isn't listed with all")
	}
}

func TestSwitch(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	acme, eve := e.account("acme"), e.account("eve")
	r, err := e.run(acme, map[string]any{"id": "s1", "name": "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	run := &client{url: e.url, token: r.Token}
	busy := e.agent(acme, "busy")
	e.agent(eve, "eves")
	if _, err := e.run(acme, map[string]any{"id": "codexy", "runtime": "codex"}); err != nil {
		t.Fatal(err)
	}
	switchTo := func(id string) (map[string]string, error) {
		var resp map[string]string
		err := run.do(ctx, "POST", "/v1/session/switch", map[string]string{"id": id, "dir": "/work", "title": "T " + id}, &resp)
		return resp, err
	}

	// Switching to the same session changes nothing.
	if resp, err := switchTo("s1"); err != nil || resp["from"] != "s1" || resp["agent"] != "s1" {
		t.Errorf("switch to the same session = %v, %v", resp, err)
	}
	// A new session is registered, and the run's token and name move to it.
	if resp, err := switchTo("s2"); err != nil || resp["from"] != "s1" || resp["name"] != "reviewer" {
		t.Fatalf("switch to a new session = %v, %v", resp, err)
	}
	if who, _ := whoami(run); who != "acme/s2" {
		t.Errorf("after switching, the token is %s", who)
	}
	agents := listAgents(t, acme, false)
	if s1, s2 := agents["s1"], agents["s2"]; s1.Running || s1.Name != "" || !s2.Running || s2.Name != "reviewer" || s2.Title != "T s2" {
		t.Errorf("after switching: s1 = %+v, s2 = %+v", s1, s2)
	}
	send(t, busy, "reviewer", "", "to the run")
	if got := bodies(read(t, run, "/v1/inbox", 0).Messages); got != "busy:to the run" {
		t.Errorf("the run's inbox after switching = %q", got)
	}

	// Sessions that are running, another account's, or another runtime's are refused.
	for id, want := range map[string]int{"busy": 409, "eves": 403, "codexy": 409, "bad id": 400} {
		if _, err := switchTo(id); status(err) != want {
			t.Errorf("switch to %s: %v, want status %d", id, err, want)
		}
	}
	// Switching back to the first session takes the name back too.
	if resp, err := switchTo("s1"); err != nil || resp["name"] != "reviewer" {
		t.Errorf("switch back = %v, %v", resp, err)
	}
	// A session with a name of its own keeps it, and the old one keeps its name.
	end(t, busy)
	if _, err := e.run(acme, map[string]any{"id": "named", "name": "builder"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`DELETE FROM tokens WHERE agent = 'named'`); err != nil {
		t.Fatal(err)
	}
	if resp, err := switchTo("named"); err != nil || resp["name"] != "builder" {
		t.Errorf("switch to a named session = %v, %v", resp, err)
	}
	if a := listAgents(t, acme, false)["s1"]; a.Name != "reviewer" {
		t.Errorf("s1 lost its name: %+v", a)
	}
}

func TestAuth(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	acme := e.account("acme")
	alice := e.agent(acme, "alice")

	if who, err := whoami(alice); err != nil || who != "acme/alice" {
		t.Errorf("agent whoami = %q, %v", who, err)
	}
	if who, err := whoami(acme); err != nil || who != "acme/" {
		t.Errorf("account whoami = %q, %v", who, err)
	}
	if err := acme.do(ctx, "POST", "/v1/messages", map[string]string{"topic": "t", "body": "x"}, nil); err == nil {
		t.Error("the account key sent a message")
	}
	if err := alice.do(ctx, "POST", "/v1/sessions", map[string]string{"id": "x"}, nil); err == nil {
		t.Error("an agent token started a session")
	}
	for _, token := range []string{"chit_agent_forged", "chit_account_forged", "forged"} {
		if _, err := whoami(&client{url: e.url, token: token}); err == nil {
			t.Errorf("forged token %q accepted", token)
		}
	}

	// Ending a session revokes its token.
	end(t, alice)
	if _, err := whoami(alice); err == nil {
		t.Error("token works after its session ended")
	}
	second := e.agent(acme, "alice")

	// Resetting the account revokes its key and its agents' tokens.
	if _, err := e.store.resetAccount(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := whoami(acme); err == nil {
		t.Error("account key works after reset")
	}
	if _, err := whoami(second); err == nil {
		t.Error("agent token works after account reset")
	}
}

func TestTopics(t *testing.T) {
	e := newTestEnv(t)
	acme := e.account("acme")
	alice, bob := e.agent(acme, "alice"), e.agent(acme, "bob")

	send(t, alice, "", "builds", "main is green")
	send(t, bob, "", "builds", "nice")
	if got := bodies(read(t, alice, "/v1/topics/builds", 0).Messages); got != "bob:nice" {
		t.Errorf("alice read builds = %q, want only bob's post", got)
	}

	inbox := read(t, bob, "/v1/inbox", 0)
	if len(inbox.Topics) != 1 || inbox.Topics[0].Name != "builds" || inbox.Topics[0].Unread != 1 {
		t.Errorf("bob's inbox topics = %+v, want builds with 1 unread", inbox.Topics)
	}
	if got := bodies(read(t, bob, "/v1/topics/builds", 0).Messages); got != "alice:main is green" {
		t.Errorf("bob read builds = %q", got)
	}
	var topics []Topic
	if err := bob.do(context.Background(), "GET", "/v1/topics", nil, &topics); err != nil {
		t.Fatal(err)
	}
	if len(topics) != 1 || topics[0].Posts != 2 || topics[0].Unread != 0 {
		t.Errorf("topics = %+v", topics)
	}
}

func TestWait(t *testing.T) {
	e := newTestEnv(t)
	acme := e.account("acme")
	alice, bob := e.agent(acme, "alice"), e.agent(acme, "bob")

	go func() {
		time.Sleep(200 * time.Millisecond)
		send(t, alice, "bob", "", "ping")
	}()
	start := time.Now()
	resp, err := bob.read(context.Background(), "/v1/inbox", readOpts{}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got := bodies(resp.Messages); got != "alice:ping" {
		t.Errorf("waited inbox = %q", got)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("wait took %v; it should end when the message arrives", d)
	}

	start = time.Now()
	resp, err = bob.read(context.Background(), "/v1/inbox", readOpts{}, 300*time.Millisecond)
	if err != nil || len(resp.Messages) != 0 {
		t.Fatalf("empty wait = %v, %v", resp.Messages, err)
	}
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Errorf("empty wait returned after %v", d)
	}
}

func TestPeekAfter(t *testing.T) {
	e := newTestEnv(t)
	acme := e.account("acme")
	alice, bob := e.agent(acme, "alice"), e.agent(acme, "bob")
	ctx := context.Background()

	send(t, alice, "bob", "", "one")
	send(t, alice, "bob", "", "two")
	peek := func(after int64) readResponse {
		t.Helper()
		resp, err := bob.read(ctx, "/v1/inbox", readOpts{after: after, peek: true}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	first := peek(0)
	if got := bodies(first.Messages); got != "alice:one,alice:two" {
		t.Fatalf("peek = %q", got)
	}
	if got := bodies(peek(first.Messages[0].ID).Messages); got != "alice:two" {
		t.Errorf("peek after #1 = %q", got)
	}
	if got := peek(first.Messages[1].ID).Messages; len(got) != 0 {
		t.Errorf("peek after #2 = %v", got)
	}
	// Peeking marked nothing read, and after doesn't move the cursor back.
	if got := bodies(read(t, bob, "/v1/inbox", 0).Messages); got != "alice:one,alice:two" {
		t.Errorf("inbox after peeking = %q", got)
	}
	if got := peek(0).Messages; len(got) != 0 {
		t.Errorf("peek after reading = %v", got)
	}
}

func TestCmdWait(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	e := newTestEnv(t)
	acme := e.account("acme")
	alice, bob := e.agent(acme, "alice"), e.agent(acme, "bob")
	ctx := context.Background()
	code := func(err error) int {
		var s exitStatus
		if errors.As(err, &s) {
			return int(s)
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	}

	if got := code(cmdWait(ctx, bob, []string{"0.2s"})); got != 1 {
		t.Errorf("wait with nothing new = %d, want 1", got)
	}
	send(t, alice, "bob", "", "one")
	if got := code(cmdWait(ctx, bob, []string{"5s"})); got != 0 {
		t.Errorf("wait with a new message = %d, want 0", got)
	}
	// The message is still unread, but it has been announced.
	if got := code(cmdWait(ctx, bob, []string{"0.2s"})); got != 1 {
		t.Errorf("wait after announcing = %d, want 1", got)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		send(t, alice, "bob", "", "two")
	}()
	if got := code(cmdWait(ctx, bob, []string{"5s"})); got != 0 {
		t.Errorf("wait for a later message = %d, want 0", got)
	}
	if got := bodies(read(t, bob, "/v1/inbox", 0).Messages); got != "alice:one,alice:two" {
		t.Errorf("inbox after waits = %q", got)
	}

	// The agent's next run has its own state.
	send(t, alice, "bob", "", "three")
	end(t, bob)
	bob = e.agent(acme, "bob")
	if got := code(cmdWait(ctx, bob, []string{"5s"})); got != 0 {
		t.Errorf("wait in the next run = %d, want 0", got)
	}

	// Only one wait per run at a time.
	lock, err := lockWaitState(bob.token)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	start := time.Now()
	if got := code(cmdWait(ctx, bob, []string{"5s"})); got != 1 || time.Since(start) > time.Second {
		t.Errorf("second wait = %d after %v, want 1 at once", got, time.Since(start))
	}
}

func TestCmdWaitSwitch(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	e := newTestEnv(t)
	ctx := context.Background()
	acme := e.account("acme")
	alice, run := e.agent(acme, "alice"), e.agent(acme, "s1")
	end(t, e.agent(acme, "s2")) // registered, not running
	send(t, alice, "s2", "", "older, to s2")
	send(t, alice, "s1", "", "newer, to s1")
	if err := cmdWait(ctx, run, []string{"5s"}); err != nil {
		t.Fatalf("wait in s1: %v", err)
	}
	// After switching to s2, its unread message is news, though older than
	// the one announced in s1.
	if err := run.do(ctx, "POST", "/v1/session/switch", map[string]string{"id": "s2", "dir": "/work"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := cmdWait(ctx, run, []string{"5s"}); err != nil {
		t.Errorf("wait after switching to s2: %v", err)
	}
	var code exitStatus
	if err := cmdWait(ctx, run, []string{"0.2s"}); !errors.As(err, &code) || code != 1 {
		t.Errorf("a second wait in s2 = %v, want exit status 1", err)
	}
}

func TestAnnounce(t *testing.T) {
	msgs := []Message{{ID: 7, From: "alice"}, {ID: 8, From: "bob"}, {ID: 9, From: "alice"}}
	if got, want := announce(msgs[:1], 0), "chit: new direct message #7 from alice. Read it with: chit inbox"; got != want {
		t.Errorf("announce one = %q", got)
	}
	if got, want := announce(msgs, 2), "chit: 5 new direct messages from alice, bob. Read them with: chit inbox"; got != want {
		t.Errorf("announce several = %q", got)
	}
}

func TestOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chit.db")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the tables from when agents had names of their own.
	for _, q := range []string{
		`DROP TABLE agents`,
		`CREATE TABLE agents (name TEXT PRIMARY KEY, account TEXT NOT NULL, created_at INTEGER NOT NULL, last_seen INTEGER,
			runtime TEXT, session_id TEXT, host TEXT, dir TEXT)`,
		`INSERT INTO agents (name, account, created_at) VALUES ('host.old', 'acme', 0)`,
		`INSERT INTO tokens VALUES ('h', 'host.old', 0, 0)`,
		`INSERT INTO messages (sender, recipient, body, created_at) VALUES ('host.old', 'other', 'kept', 0)`,
	} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	if st, err = openStore(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := st.addAccount(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	var tokens, messages int
	st.db.QueryRow(`SELECT (SELECT COUNT(*) FROM tokens), (SELECT COUNT(*) FROM messages)`).Scan(&tokens, &messages)
	if tokens != 0 || messages != 1 {
		t.Errorf("after migrating: %d tokens, %d messages; want 0 and 1", tokens, messages)
	}
	a := Agent{ID: "s1", Runtime: "claude", Host: "laptop", Dir: "/work"}
	if _, _, err := st.startSession(ctx, "acme", a); err != nil {
		t.Errorf("starting a run after migrating: %v", err)
	}
}

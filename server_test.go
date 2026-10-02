package main

import (
	"context"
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
	return &testEnv{t, ts.URL, st}
}

// account creates an account and returns a client that uses its key.
func (e *testEnv) account(name string) *client {
	key, err := e.store.addAccount(context.Background(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return &client{url: e.url, token: key}
}

// agent registers an agent in acct and returns a client with a new token for it.
func (e *testEnv) agent(acct *client, name string) *client {
	ctx := context.Background()
	if err := acct.do(ctx, "POST", "/v1/agents", map[string]string{"name": name}, nil); err != nil {
		e.t.Fatal(err)
	}
	return e.session(acct, name)
}

func (e *testEnv) session(acct *client, name string) *client {
	var s struct{ Token string }
	if err := acct.do(context.Background(), "POST", "/v1/sessions", map[string]string{"agent": name}, &s); err != nil {
		e.t.Fatal(err)
	}
	return &client{url: e.url, token: s.Token}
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
	resp, err := c.read(context.Background(), path, last, 0)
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

func TestNormName(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"builder", "builder"},
		{" Team.Codex ", "team.codex"},
		{"host.claude.ffreport", "host.claude.ffreport"},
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

func TestAccounts(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	acme, eve := e.account("acme"), e.account("eve")
	bob := e.agent(acme, "bob")
	carol := e.agent(eve, "carol")

	// Agents in different accounts can message each other.
	send(t, carol, "bob", "", "hello from eve")
	if got := bodies(read(t, bob, "/v1/inbox", 0).Messages); got != "carol:hello from eve" {
		t.Errorf("bob's inbox = %q", got)
	}

	// Agent names are unique across accounts, and an account can't manage
	// another account's agents.
	for _, try := range []struct{ method, path, body string }{
		{"POST", "/v1/agents", "bob"},
		{"POST", "/v1/sessions", "bob"},
		{"DELETE", "/v1/agents/bob", ""},
	} {
		var in any
		if try.body != "" {
			in = map[string]string{"name": try.body, "agent": try.body}
		}
		if err := eve.do(ctx, try.method, try.path, in, nil); err == nil {
			t.Errorf("eve's key could %s %s %s", try.method, try.path, try.body)
		}
	}
	if err := acme.do(ctx, "POST", "/v1/sessions", map[string]string{"agent": "nobody"}, nil); err == nil {
		t.Error("started a session for an agent that doesn't exist")
	}
	if err := acme.do(ctx, "POST", "/v1/agents", map[string]string{"name": "team.codex"}, nil); err != nil {
		t.Errorf("adding a dotted agent name: %v", err)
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
	if err := alice.do(ctx, "POST", "/v1/sessions", map[string]string{"agent": "alice"}, nil); err == nil {
		t.Error("an agent token started a session")
	}
	for _, token := range []string{"chit_agent_forged", "chit_account_forged", "forged"} {
		if _, err := whoami(&client{url: e.url, token: token}); err == nil {
			t.Errorf("forged token %q accepted", token)
		}
	}

	// Ending a session revokes only that token.
	second := e.session(acme, "alice")
	if err := alice.do(ctx, "DELETE", "/v1/session", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := whoami(alice); err == nil {
		t.Error("token works after its session ended")
	}
	if _, err := whoami(second); err != nil {
		t.Errorf("other session stopped working: %v", err)
	}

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

func TestRemoveAgent(t *testing.T) {
	e := newTestEnv(t)
	acme := e.account("acme")
	alice, bob := e.agent(acme, "alice"), e.agent(acme, "bob")
	if err := acme.do(context.Background(), "DELETE", "/v1/agents/bob", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := whoami(bob); err == nil {
		t.Error("removed agent's token still works")
	}
	if err := alice.do(context.Background(), "POST", "/v1/messages", map[string]string{"to": "bob", "body": "x"}, nil); err == nil {
		t.Error("sent a message to a removed agent")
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
	resp, err := bob.read(context.Background(), "/v1/inbox", 0, 10*time.Second)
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
	resp, err = bob.read(context.Background(), "/v1/inbox", 0, 300*time.Millisecond)
	if err != nil || len(resp.Messages) != 0 {
		t.Fatalf("empty wait = %v, %v", resp.Messages, err)
	}
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Errorf("empty wait returned after %v", d)
	}
}

func TestOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chit.db")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the first prototype's agents table.
	for _, q := range []string{
		`DROP TABLE agents`,
		`CREATE TABLE agents (name TEXT PRIMARY KEY, token_hash TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, last_seen INTEGER)`,
		`INSERT INTO agents VALUES ('host.old', 'x', 0, NULL)`,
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
	if _, err := st.addAccount(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	if err := st.addAgent(context.Background(), "acme", "host.old"); err != nil {
		t.Errorf("adding an agent after migrating: %v", err)
	}
}

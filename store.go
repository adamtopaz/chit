package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS accounts (
	name       TEXT PRIMARY KEY,
	key_hash   TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL
);
-- An agent is one session of a coding agent runtime, such as Claude Code, and
-- its ID is the runtime's own ID for the session. chit run registers it.
CREATE TABLE IF NOT EXISTS agents (
	id         TEXT PRIMARY KEY,
	account    TEXT NOT NULL,
	runtime    TEXT NOT NULL,
	name       TEXT UNIQUE,             -- optional, to send to it by
	title      TEXT NOT NULL DEFAULT '', -- the runtime's title for the session
	host       TEXT NOT NULL,           -- where it last ran
	dir        TEXT NOT NULL,           -- the directory it runs in
	created_at INTEGER NOT NULL,
	last_seen  INTEGER
);
-- One token per chit run, deleted when its command exits. A run is live while
-- it keeps using its token; see runLease.
CREATE TABLE IF NOT EXISTS tokens (
	hash       TEXT PRIMARY KEY,
	agent      TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	last_used  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS tokens_agent ON tokens (agent);
CREATE TABLE IF NOT EXISTS messages (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	sender     TEXT NOT NULL,
	recipient  TEXT,
	topic      TEXT,
	body       TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	CHECK ((recipient IS NULL) != (topic IS NULL))
);
CREATE INDEX IF NOT EXISTS messages_recipient ON messages (recipient, id) WHERE recipient IS NOT NULL;
CREATE INDEX IF NOT EXISTS messages_topic ON messages (topic, id) WHERE topic IS NOT NULL;
-- How far each agent has read each stream (its inbox, or a topic).
CREATE TABLE IF NOT EXISTS cursors (
	agent   TEXT NOT NULL,
	stream  TEXT NOT NULL,
	last_id INTEGER NOT NULL,
	PRIMARY KEY (agent, stream)
);
`

const (
	pageSize = 100 // the most unread messages returned by one read

	accountKeyPrefix = "chit_account_"
	agentTokenPrefix = "chit_agent_"
	// tokenIdle is how long an unused agent token lasts. Tokens are normally
	// deleted when chit run's command exits; this catches runs that were killed.
	tokenIdle = 30 * 24 * time.Hour
	// runLease is how long a run counts as live after it last used its token.
	// chit run sends a heartbeat more often than this, so a run that was killed
	// stops blocking new runs of its agent within runLease.
	runLease = 90 * time.Second
	// recentAgents is how long chit agents keeps listing an agent that has stopped.
	recentAgents = 7 * 24 * time.Hour
	// minPrefix is the shortest prefix of an agent's ID that can stand for it.
	minPrefix = 4
)

var (
	nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

	errBadToken      = errors.New("invalid token")
	errAccountExists = errors.New("account already exists")
	errNoSuchAccount = errors.New("no such account")
	errNoSuchAgent   = errors.New("no such agent")
	errAmbiguous     = errors.New("more than one agent matches")
	errNotYours      = errors.New("agent belongs to another account")
	errRunning       = errors.New("agent is already running")
	errWrongRuntime  = errors.New("agent runs another runtime")
	errNameTaken     = errors.New("another agent has that name")
)

// normName lowercases a name or ID and checks that it is valid.
func normName(kind, s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if !nameRE.MatchString(s) {
		return "", fmt.Errorf("invalid %s %q: use up to 64 of a-z 0-9 . _ -, starting with a letter or digit", kind, s)
	}
	return s, nil
}

type Message struct {
	ID       int64     `json:"id"`
	From     string    `json:"from"`
	FromName string    `json:"from_name,omitempty"` // the sender's name, if it has one
	To       string    `json:"to,omitempty"`
	ToName   string    `json:"to_name,omitempty"` // set when sending only
	Topic    string    `json:"topic,omitempty"`
	Body     string    `json:"body"`
	Time     time.Time `json:"time"`
}

type Account struct {
	Name    string    `json:"name"`
	Agents  int       `json:"agents"`
	Created time.Time `json:"created"`
}

type Agent struct {
	ID       string     `json:"id"`
	Name     string     `json:"name,omitempty"`
	Runtime  string     `json:"runtime"`
	Title    string     `json:"title,omitempty"`
	Host     string     `json:"host"`
	Dir      string     `json:"dir"`
	Running  bool       `json:"running"`
	LastSeen *time.Time `json:"last_seen,omitempty"`
}

type Topic struct {
	Name     string    `json:"name"`
	Posts    int       `json:"posts"`
	Unread   int       `json:"unread"`
	LastPost time.Time `json:"last_post"`
}

// caller is who made a request: an account, using its key, or one of the
// account's agents, using a token from chit run.
type caller struct {
	account string
	agent   string // empty for an account key
}

// A stream is a sequence of messages that an agent reads with one cursor:
// its direct-message inbox, or a topic.
type stream struct {
	cursor string // key in the cursors table
	column string // messages column that selects the stream
	value  string
}

func inboxStream(agent string) stream { return stream{"@inbox", "recipient", agent} }
func topicStream(topic string) stream { return stream{topic, "topic", topic} }

type store struct{ db *sql.DB }

func openStore(path string) (*store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Create the file ourselves so that messages aren't readable by other users.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// Agents used to have names of their own rather than being runtime sessions.
	// They can't be carried over, so drop them; their messages stay.
	var cols, hasID int
	err = db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(name = 'id'), 0) FROM pragma_table_info('agents')`).Scan(&cols, &hasID)
	if err == nil && cols > 0 && hasID == 0 {
		_, err = db.Exec(`DROP TABLE agents; DROP TABLE IF EXISTS tokens; DROP TABLE IF EXISTS cursors`)
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &store{db}, nil
}

func (s *store) Close() error { return s.db.Close() }

func newSecret(prefix string) (secret, hash string) {
	secret = prefix + rand.Text()
	return secret, hashSecret(secret)
}

func hashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// addAccount creates an account and returns its key. Only the key's hash is stored.
func (s *store) addAccount(ctx context.Context, name string) (string, error) {
	key, hash := newSecret(accountKeyPrefix)
	res, err := s.db.ExecContext(ctx, `INSERT INTO accounts (name, key_hash, created_at) VALUES (?, ?, ?)
		ON CONFLICT (name) DO NOTHING`, name, hash, time.Now().UnixMilli())
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", errAccountExists
	}
	return key, nil
}

// resetAccount gives an account a new key. The old key and every token issued
// to the account's agents stop working.
func (s *store) resetAccount(ctx context.Context, name string) (string, error) {
	key, hash := newSecret(accountKeyPrefix)
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE accounts SET key_hash = ? WHERE name = ?`, hash, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNoSuchAccount
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM tokens WHERE agent IN (SELECT id FROM agents WHERE account = ?)`, name)
		return err
	})
	return key, err
}

// removeAccount deletes an account and its agents. Their messages stay in the history.
func (s *store) removeAccount(ctx context.Context, name string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE name = ?`, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNoSuchAccount
		}
		for _, q := range []string{
			`DELETE FROM tokens WHERE agent IN (SELECT id FROM agents WHERE account = ?)`,
			`DELETE FROM cursors WHERE agent IN (SELECT id FROM agents WHERE account = ?)`,
			`DELETE FROM agents WHERE account = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, name); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *store) listAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, created_at,
		(SELECT COUNT(*) FROM agents WHERE account = accounts.name) FROM accounts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := []Account{}
	for rows.Next() {
		var a Account
		var created int64
		if err := rows.Scan(&a.Name, &created, &a.Agents); err != nil {
			return nil, err
		}
		a.Created = time.UnixMilli(created)
		accounts = append(accounts, a)
	}
	return accounts, rows.Err()
}

// listAgents lists agents, most recently seen first: all of them, or only those
// seen within recentAgents.
func (s *store) listAgents(ctx context.Context, all bool) ([]Agent, error) {
	now := time.Now()
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(name, ''), runtime, title, host, dir, last_seen,
		EXISTS (SELECT 1 FROM tokens WHERE agent = agents.id AND last_used >= ?)
		FROM agents WHERE ? OR last_seen >= ? ORDER BY last_seen DESC, id`,
		now.Add(-runLease).UnixMilli(), all, now.Add(-recentAgents).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := []Agent{}
	for rows.Next() {
		var a Agent
		var seen sql.NullInt64
		if err := rows.Scan(&a.ID, &a.Name, &a.Runtime, &a.Title, &a.Host, &a.Dir, &seen, &a.Running); err != nil {
			return nil, err
		}
		if seen.Valid {
			t := time.UnixMilli(seen.Int64)
			a.LastSeen = &t
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

// resolveAgent returns the ID of the agent that ref stands for: its name, its
// ID, or a prefix of its ID at least minPrefix long that no other ID shares.
func (s *store) resolveAgent(ctx context.Context, ref string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM agents WHERE name = ? OR id = ? ORDER BY name = ? DESC`,
		ref, ref, ref).Scan(&id)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if len(ref) < minPrefix {
		return "", errNoSuchAgent
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM agents WHERE substr(id, 1, ?) = ? LIMIT 2`, len(ref), ref)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	switch {
	case rows.Err() != nil:
		return "", rows.Err()
	case len(ids) == 0:
		return "", errNoSuchAgent
	case len(ids) > 1:
		return "", errAmbiguous
	}
	return ids[0], nil
}

// agentName returns an agent's name, or "" if it has none.
func (s *store) agentName(ctx context.Context, id string) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(name, '') FROM agents WHERE id = ?`, id).Scan(&name)
	return name, err
}

// startSession starts a run of agent a and issues its token. The agent is
// registered to account if this is its first run; otherwise it must belong to
// account, run the same runtime and have no live run. The run records a's host,
// directory and title, and its name if it has one; an empty name or title keeps
// the old one. It returns the agent's name, or with errRunning the host it runs
// on, or with errNameTaken the ID of the agent with that name.
func (s *store) startSession(ctx context.Context, account string, a Agent) (token, info string, err error) {
	token, hash := newSecret(agentTokenPrefix)
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var owner, runtime, host string
		err := tx.QueryRowContext(ctx, `SELECT account, runtime, host FROM agents WHERE id = ?`, a.ID).
			Scan(&owner, &runtime, &host)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case owner != account:
			return errNotYours
		case runtime != a.Runtime:
			info = runtime
			return errWrongRuntime
		}

		now := time.Now()
		var live bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tokens WHERE agent = ? AND last_used >= ?)`,
			a.ID, now.Add(-runLease).UnixMilli()).Scan(&live)
		if err != nil {
			return err
		}
		if live {
			info = host
			return errRunning
		}
		if a.Name != "" {
			err := tx.QueryRowContext(ctx, `SELECT id FROM agents WHERE name = ? AND id != ?`, a.Name, a.ID).Scan(&info)
			if err == nil {
				return errNameTaken
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		err = tx.QueryRowContext(ctx, `
			INSERT INTO agents (id, account, runtime, name, title, host, dir, created_at, last_seen)
			VALUES (?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
				name = COALESCE(excluded.name, name),
				title = CASE WHEN excluded.title != '' THEN excluded.title ELSE title END,
				host = excluded.host, dir = excluded.dir, last_seen = excluded.last_seen
			RETURNING COALESCE(name, '')`,
			a.ID, account, a.Runtime, a.Name, a.Title, a.Host, a.Dir, now.UnixMilli(), now.UnixMilli()).Scan(&info)
		if err != nil {
			return err
		}
		// The agent's other tokens belong to runs that ended without saying so.
		if _, err := tx.ExecContext(ctx, `DELETE FROM tokens WHERE agent = ? OR last_used < ?`,
			a.ID, now.Add(-tokenIdle).UnixMilli()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO tokens (hash, agent, created_at, last_used) VALUES (?, ?, ?, ?)`,
			hash, a.ID, now.UnixMilli(), now.UnixMilli())
		return err
	})
	if err != nil {
		return "", info, err
	}
	return token, info, nil
}

// switchSession moves the run that holds token to session a.ID, as when Claude
// Code's /clear or /resume changes the session the run is in. The token stays
// the same, so the runtime keeps using it, but now as a.ID. A session the
// account hasn't run yet is registered, with a's directory and title; one it
// has must run the same runtime and have no live run. The run's name moves with
// it, unless a.ID has a name of its own. It returns the session the run was in
// and the new one's name, or with errRunning the host that one runs on.
func (s *store) switchSession(ctx context.Context, token string, a Agent) (prev, info string, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var cur Agent
		var account string
		err := tx.QueryRowContext(ctx, `SELECT a.id, a.account, a.runtime, a.host, COALESCE(a.name, '')
			FROM tokens t JOIN agents a ON a.id = t.agent WHERE t.hash = ?`, hashSecret(token)).
			Scan(&cur.ID, &account, &cur.Runtime, &cur.Host, &cur.Name)
		if errors.Is(err, sql.ErrNoRows) {
			return errBadToken
		}
		if err != nil {
			return err
		}
		prev = cur.ID
		if a.ID == cur.ID {
			info = cur.Name
			return nil
		}

		now := time.Now().UnixMilli()
		var owner, runtime, name, host string
		err = tx.QueryRowContext(ctx, `SELECT account, runtime, COALESCE(name, ''), host FROM agents WHERE id = ?`, a.ID).
			Scan(&owner, &runtime, &name, &host)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO agents (id, account, runtime, title, host, dir, created_at, last_seen)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, a.ID, account, cur.Runtime, a.Title, cur.Host, a.Dir, now, now)
			if err != nil {
				return err
			}
		case err != nil:
			return err
		case owner != account:
			return errNotYours
		case runtime != cur.Runtime:
			info = runtime
			return errWrongRuntime
		default:
			var live bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tokens WHERE agent = ? AND last_used >= ?)`,
				a.ID, time.Now().Add(-runLease).UnixMilli()).Scan(&live)
			if err != nil {
				return err
			}
			if live {
				info = host
				return errRunning
			}
			_, err = tx.ExecContext(ctx, `UPDATE agents SET title = CASE WHEN ? != '' THEN ? ELSE title END,
				host = ?, last_seen = ? WHERE id = ?`, a.Title, a.Title, cur.Host, now, a.ID)
			if err != nil {
				return err
			}
		}

		info = name
		if name == "" && cur.Name != "" {
			info = cur.Name
			if _, err := tx.ExecContext(ctx, `UPDATE agents SET name = NULL WHERE id = ?`, cur.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE agents SET name = ? WHERE id = ?`, cur.Name, a.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET last_seen = ? WHERE id = ?`, now, cur.ID); err != nil {
			return err
		}
		// a.ID's other tokens belong to runs that ended without saying so.
		if _, err := tx.ExecContext(ctx, `DELETE FROM tokens WHERE agent = ?`, a.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tokens SET agent = ? WHERE hash = ?`, a.ID, hashSecret(token))
		return err
	})
	return prev, info, err
}

// agentInfo returns an agent's name and directory.
func (s *store) agentInfo(ctx context.Context, id string) (name, dir string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(name, ''), dir FROM agents WHERE id = ?`, id).Scan(&name, &dir)
	return name, dir, err
}

func (s *store) endSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tokens WHERE hash = ?`, hashSecret(token))
	return err
}

// setTitle records an agent's current title, as its runtime names the session.
func (s *store) setTitle(ctx context.Context, agent, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agents SET title = ? WHERE id = ?`, title, agent)
	return err
}

// authenticate works out who owns secret, an account key or an agent token,
// and records when the agent was last seen.
func (s *store) authenticate(ctx context.Context, secret string) (caller, error) {
	var c caller
	var err error
	hash, now := hashSecret(secret), time.Now().UnixMilli()
	switch {
	case strings.HasPrefix(secret, accountKeyPrefix):
		err = s.db.QueryRowContext(ctx, `SELECT name FROM accounts WHERE key_hash = ?`, hash).Scan(&c.account)
	case strings.HasPrefix(secret, agentTokenPrefix):
		err = s.db.QueryRowContext(ctx, `UPDATE tokens SET last_used = ? WHERE hash = ? RETURNING agent`,
			now, hash).Scan(&c.agent)
		if err == nil {
			err = s.db.QueryRowContext(ctx, `UPDATE agents SET last_seen = ? WHERE id = ? RETURNING account`,
				now, c.agent).Scan(&c.account)
		}
	default:
		return c, errBadToken
	}
	if errors.Is(err, sql.ErrNoRows) {
		return caller{}, errBadToken
	}
	return c, err
}

func (s *store) addMessage(ctx context.Context, m *Message) error {
	m.Time = time.Now()
	return s.db.QueryRowContext(ctx,
		`INSERT INTO messages (sender, recipient, topic, body, created_at) VALUES (?, ?, ?, ?, ?) RETURNING id`,
		m.From, nullIfEmpty(m.To), nullIfEmpty(m.Topic), m.Body, m.Time.UnixMilli()).Scan(&m.ID)
}

// readOpts changes what store.read returns.
type readOpts struct {
	last       int    // return the last messages instead of the unread ones
	after      int64  // skip unread messages up to this ID
	afterAgent string // but only if reading this agent's messages
	peek       bool   // don't mark anything read
}

// read returns the messages in st that agent hasn't read yet, oldest first, and marks
// them read. It skips the agent's own messages and returns at most pageSize, plus the
// number still unread. If o.last > 0 it instead returns the last messages in st, read
// or not, and marks the whole stream read.
func (s *store) read(ctx context.Context, agent string, st stream, o readOpts) ([]Message, int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()

	var cursor int64
	err = tx.QueryRowContext(ctx, `SELECT last_id FROM cursors WHERE agent = ? AND stream = ?`,
		agent, st.cursor).Scan(&cursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}

	const cols = `SELECT m.id, m.sender, COALESCE(a.name, ''), COALESCE(m.recipient, ''), COALESCE(m.topic, ''),
		m.body, m.created_at FROM messages m LEFT JOIN agents a ON a.id = m.sender`
	where := ` WHERE m.` + st.column + ` = ?`
	var rows *sql.Rows
	if o.last > 0 {
		rows, err = tx.QueryContext(ctx, `SELECT * FROM (`+cols+where+` ORDER BY m.id DESC LIMIT ?) ORDER BY 1`,
			st.value, o.last)
	} else {
		rows, err = tx.QueryContext(ctx, cols+where+` AND m.id > ? AND m.sender != ? ORDER BY m.id LIMIT ?`,
			st.value, max(cursor, o.after), agent, pageSize)
	}
	if err != nil {
		return nil, 0, err
	}
	msgs, err := scanMessages(rows)
	if err != nil || len(msgs) == 0 {
		return msgs, 0, err
	}

	newCursor := msgs[len(msgs)-1].ID
	var more int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages m`+where+` AND m.id > ? AND m.sender != ?`,
		st.value, newCursor, agent).Scan(&more)
	if err != nil {
		return nil, 0, err
	}
	if o.peek {
		return msgs, more, nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO cursors (agent, stream, last_id) VALUES (?, ?, ?)
		ON CONFLICT (agent, stream) DO UPDATE SET last_id = max(last_id, excluded.last_id)`,
		agent, st.cursor, newCursor)
	if err != nil {
		return nil, 0, err
	}
	return msgs, more, tx.Commit()
}

// topics lists every topic, most recently active first, with agent's unread counts.
func (s *store) topics(ctx context.Context, agent string) ([]Topic, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.topic, COUNT(*), MAX(m.created_at),
		       COALESCE(SUM(m.id > COALESCE(c.last_id, 0) AND m.sender != ?), 0)
		FROM messages m
		LEFT JOIN cursors c ON c.agent = ? AND c.stream = m.topic
		WHERE m.topic IS NOT NULL
		GROUP BY m.topic
		ORDER BY MAX(m.id) DESC`, agent, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	topics := []Topic{}
	for rows.Next() {
		var t Topic
		var last int64
		if err := rows.Scan(&t.Name, &t.Posts, &last, &t.Unread); err != nil {
			return nil, err
		}
		t.LastPost = time.UnixMilli(last)
		topics = append(topics, t)
	}
	return topics, rows.Err()
}

func (s *store) inTx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	msgs := []Message{}
	for rows.Next() {
		var m Message
		var created int64
		if err := rows.Scan(&m.ID, &m.From, &m.FromName, &m.To, &m.Topic, &m.Body, &created); err != nil {
			return nil, err
		}
		m.Time = time.UnixMilli(created)
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

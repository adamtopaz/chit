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
CREATE TABLE IF NOT EXISTS agents (
	name       TEXT PRIMARY KEY,
	account    TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	last_seen  INTEGER,
	-- The runtime session that every chit run of the agent resumes; see Binding.
	runtime    TEXT,
	session_id TEXT,
	host       TEXT,
	dir        TEXT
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
)

var (
	nameRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	sessionIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

	errBadToken      = errors.New("invalid token")
	errAccountExists = errors.New("account already exists")
	errNoSuchAccount = errors.New("no such account")
	errAgentExists   = errors.New("agent already exists")
	errNoSuchAgent   = errors.New("no such agent")
	errRunning       = errors.New("agent is already running")
	errUnbound       = errors.New("agent has no session yet")
	errWrongRuntime  = errors.New("agent runs another runtime")
	errWrongHost     = errors.New("agent's session is on another host")
)

// normName lowercases an account, agent or topic name and checks that it is valid.
// Agent names are unique across the server, whichever account owns the agent.
func normName(kind, s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if !nameRE.MatchString(s) {
		return "", fmt.Errorf("invalid %s name %q: use up to 64 of a-z 0-9 . _ -, starting with a letter or digit", kind, s)
	}
	return s, nil
}

type Message struct {
	ID    int64     `json:"id"`
	From  string    `json:"from"`
	To    string    `json:"to,omitempty"`
	Topic string    `json:"topic,omitempty"`
	Body  string    `json:"body"`
	Time  time.Time `json:"time"`
}

type Account struct {
	Name    string    `json:"name"`
	Agents  int       `json:"agents"`
	Created time.Time `json:"created"`
}

type Agent struct {
	Name     string     `json:"name"`
	Runtime  string     `json:"runtime,omitempty"` // empty until its first run
	Running  bool       `json:"running"`
	LastSeen *time.Time `json:"last_seen,omitempty"`
}

// A Binding ties an agent to one session of a coding agent runtime, such as
// Claude Code. The agent's first run starts the session, and every later run
// resumes it, on the same host and in the same directory.
type Binding struct {
	Runtime   string `json:"runtime"`
	SessionID string `json:"session_id"` // the runtime's own ID for the session
	Host      string `json:"host"`
	Dir       string `json:"dir"`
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
	// The first prototype gave each agent a single token and had no accounts.
	// Its agents can't be carried over, so drop them; their messages stay.
	var old int
	err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('agents') WHERE name = 'token_hash'`).Scan(&old)
	if err == nil && old > 0 {
		_, err = db.Exec(`DROP TABLE agents`)
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	// Agents had no bindings before chit run resumed sessions.
	var bound int
	if err == nil {
		err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('agents') WHERE name = 'runtime'`).Scan(&bound)
	}
	if err == nil && bound == 0 {
		for _, col := range []string{"runtime", "session_id", "host", "dir"} {
			if _, err = db.Exec(`ALTER TABLE agents ADD COLUMN ` + col + ` TEXT`); err != nil {
				break
			}
		}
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
		_, err = tx.ExecContext(ctx, `DELETE FROM tokens WHERE agent IN (SELECT name FROM agents WHERE account = ?)`, name)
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
			`DELETE FROM tokens WHERE agent IN (SELECT name FROM agents WHERE account = ?)`,
			`DELETE FROM cursors WHERE agent IN (SELECT name FROM agents WHERE account = ?)`,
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

// addAgent registers agent in account.
func (s *store) addAgent(ctx context.Context, account, agent string) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO agents (name, account, created_at) VALUES (?, ?, ?)
		ON CONFLICT (name) DO NOTHING`, agent, account, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errAgentExists
	}
	return nil
}

// removeAgent deletes an agent of account, with its tokens and read cursors.
// Its messages stay in the history.
func (s *store) removeAgent(ctx context.Context, account, agent string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE name = ? AND account = ?`, agent, account)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNoSuchAgent
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tokens WHERE agent = ?`, agent); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM cursors WHERE agent = ?`, agent)
		return err
	})
}

func (s *store) listAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, COALESCE(runtime, ''), last_seen,
		EXISTS (SELECT 1 FROM tokens WHERE agent = agents.name AND last_used >= ?)
		FROM agents ORDER BY name`, time.Now().Add(-runLease).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := []Agent{}
	for rows.Next() {
		var a Agent
		var seen sql.NullInt64
		if err := rows.Scan(&a.Name, &a.Runtime, &seen, &a.Running); err != nil {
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

func (s *store) agentExists(ctx context.Context, agent string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE name = ?`, agent).Scan(&n)
	return n > 0, err
}

// startSession starts a run of an agent of account and issues its token, unless
// the agent already has a live run. It returns the agent's binding, which is want
// if the agent had none or fresh is set. Otherwise want must name the same
// runtime, or none, and the same host; the binding comes back with the error if
// not, and with errRunning.
func (s *store) startSession(ctx context.Context, account, agent string, want Binding, fresh bool) (string, Binding, error) {
	token, hash := newSecret(agentTokenPrefix)
	var b Binding
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(runtime, ''), COALESCE(session_id, ''),
			COALESCE(host, ''), COALESCE(dir, '') FROM agents WHERE name = ? AND account = ?`,
			agent, account).Scan(&b.Runtime, &b.SessionID, &b.Host, &b.Dir)
		if errors.Is(err, sql.ErrNoRows) {
			return errNoSuchAgent
		}
		if err != nil {
			return err
		}

		now := time.Now()
		var live bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tokens WHERE agent = ? AND last_used >= ?)`,
			agent, now.Add(-runLease).UnixMilli()).Scan(&live)
		if err != nil {
			return err
		}
		if live {
			return errRunning
		}

		switch {
		case b.Runtime == "" || fresh:
			if want.Runtime == "" {
				want.Runtime = b.Runtime // --new without a runtime keeps the old one
			}
			if want.Runtime == "" {
				return errUnbound
			}
			b = want
			_, err = tx.ExecContext(ctx, `UPDATE agents SET runtime = ?, session_id = ?, host = ?, dir = ? WHERE name = ?`,
				b.Runtime, b.SessionID, b.Host, b.Dir, agent)
			if err != nil {
				return err
			}
		case want.Runtime != "" && want.Runtime != b.Runtime:
			return errWrongRuntime
		case want.Host != b.Host:
			return errWrongHost
		}

		// The agent's other tokens belong to runs that ended without saying so.
		if _, err := tx.ExecContext(ctx, `DELETE FROM tokens WHERE agent = ? OR last_used < ?`,
			agent, now.Add(-tokenIdle).UnixMilli()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO tokens (hash, agent, created_at, last_used) VALUES (?, ?, ?, ?)`,
			hash, agent, now.UnixMilli(), now.UnixMilli())
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE agents SET last_seen = ? WHERE name = ?`, now.UnixMilli(), agent)
		return err
	})
	if err != nil {
		return "", b, err
	}
	return token, b, nil
}

func (s *store) endSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tokens WHERE hash = ?`, hashSecret(token))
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
			err = s.db.QueryRowContext(ctx, `UPDATE agents SET last_seen = ? WHERE name = ? RETURNING account`,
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
	last  int   // return the last messages instead of the unread ones
	after int64 // skip unread messages up to this ID
	peek  bool  // don't mark anything read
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

	const cols = `SELECT id, sender, COALESCE(recipient, ''), COALESCE(topic, ''), body, created_at FROM messages`
	where := ` WHERE ` + st.column + ` = ?`
	var rows *sql.Rows
	if o.last > 0 {
		rows, err = tx.QueryContext(ctx, `SELECT * FROM (`+cols+where+` ORDER BY id DESC LIMIT ?) ORDER BY id`,
			st.value, o.last)
	} else {
		rows, err = tx.QueryContext(ctx, cols+where+` AND id > ? AND sender != ? ORDER BY id LIMIT ?`,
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
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`+where+` AND id > ? AND sender != ?`,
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
		if err := rows.Scan(&m.ID, &m.From, &m.To, &m.Topic, &m.Body, &created); err != nil {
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

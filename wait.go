package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// cmdWait waits until new direct messages arrive, says who sent them without
// marking them read, and returns. If DUR passes first it exits with status 1.
//
// It's meant for hooks that wake an idle agent, so each run of an agent
// remembers the last message it announced: a message the agent leaves unread is
// announced once, not every time the hook runs again. Only one chit wait per run
// can wait at a time; another one exits with status 1 straight away.
func cmdWait(ctx context.Context, c *client, args []string) error {
	var limit waitFlag
	switch len(args) {
	case 0:
	case 1:
		if err := limit.Set(args[0]); err != nil {
			return err
		}
	default:
		return errors.New("usage: chit wait [DUR]")
	}

	state, err := lockWaitState(c.token)
	if err != nil {
		return err
	}
	defer state.Close()
	agent, after := readWaitState(state)

	deadline := time.Now().Add(time.Duration(limit))
	for {
		wait := waitChunk
		if limit > 0 {
			if wait = time.Until(deadline); wait <= 0 {
				return exitStatus(1)
			}
		}
		resp, err := c.read(ctx, "/v1/inbox", readOpts{after: after, afterAgent: agent, peek: true}, wait)
		if err != nil {
			return err
		}
		if resp.Agent != agent {
			// The run has switched sessions, so the server ignored after:
			// whatever is unread in this inbox is news.
			agent, after = resp.Agent, 0
		}
		if len(resp.Messages) == 0 {
			continue
		}
		if err := writeWaitState(state, agent, resp.Messages[len(resp.Messages)-1].ID); err != nil {
			return err
		}
		fmt.Println(announce(resp.Messages, resp.More))
		return nil
	}
}

// announce says who sent msgs, but not what they say: whatever reads it, such
// as an agent's hook, never sees text that another agent wrote.
func announce(msgs []Message, more int) string {
	if n := len(msgs) + more; n > 1 {
		var from []string
		for _, m := range msgs {
			if label := agentLabel(m.From, m.FromName); !slices.Contains(from, label) {
				from = append(from, label)
			}
		}
		return fmt.Sprintf("chit: %d new direct messages from %s. Read them with: chit inbox",
			n, strings.Join(from, ", "))
	}
	return fmt.Sprintf("chit: new direct message #%d from %s. Read it with: chit inbox",
		msgs[0].ID, agentLabel(msgs[0].From, msgs[0].FromName))
}

// waitStatePath is where chit wait keeps the last message it announced for the
// run that holds token. The name comes from a hash, so it doesn't reveal the token.
func waitStatePath(token string) (string, error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		var err error
		if dir, err = os.UserCacheDir(); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "chit", "wait-"+hashSecret(token)[:16]), nil
}

// lockWaitState opens the state file for token and locks it, so that only one
// chit wait per run waits at a time. The lock goes when the process ends.
func lockWaitState(token string) (*os.File, error) {
	path, err := waitStatePath(token)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			fmt.Fprintln(os.Stderr, "chit: another chit wait is already waiting for this agent")
			return nil, exitStatus(1)
		}
		return nil, err
	}
	return f, nil
}

// readWaitState returns the agent whose inbox chit wait last read, and the ID
// of the last message it announced there.
func readWaitState(f *os.File) (string, int64) {
	b := make([]byte, 256)
	n, _ := f.ReadAt(b, 0) // a short read ends in io.EOF
	agent, last, _ := strings.Cut(strings.TrimSpace(string(b[:n])), " ")
	id, err := strconv.ParseInt(last, 10, 64)
	if err != nil {
		return "", 0 // a new or damaged file: announce everything unread
	}
	return agent, id
}

func writeWaitState(f *os.File, agent string, id int64) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err := f.WriteAt([]byte(agent+" "+strconv.FormatInt(id, 10)+"\n"), 0)
	return err
}

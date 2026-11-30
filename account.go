package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// keyFile is where chit login saves the account key.
func keyFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "chit", "account-key"), nil
}

func accountKey() (string, error) {
	if key := os.Getenv("CHIT_ACCOUNT_KEY"); key != "" {
		return key, nil
	}
	path, err := keyFile()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("no account key: save yours with chit login " +
			"(the server's operator creates accounts with chit admin add ACCOUNT)")
	}
	return strings.TrimSpace(string(b)), err
}

// accountClient authenticates with the account key.
func accountClient() (*client, error) {
	key, err := accountKey()
	if err != nil {
		return nil, err
	}
	return &client{url: serverURL(), token: key}, nil
}

// cmdLogin checks an account key with the server and saves it for later commands.
func cmdLogin(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return errors.New("usage: chit login, with the account key on stdin")
	}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprint(os.Stderr, "Account key: ")
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return err
	}
	key := strings.TrimSpace(line)
	if key == "" {
		return errors.New("no account key given")
	}

	c := &client{url: serverURL(), token: key}
	var who struct{ Account, Agent string }
	if err := c.do(ctx, "GET", "/v1/whoami", nil, &who); err != nil {
		return err
	}
	if who.Agent != "" {
		return errors.New("that's an agent token, not an account key")
	}
	path, err := keyFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil { // in case it already existed
		return err
	}
	fmt.Printf("Saved the key for account %s in %s.\n", who.Account, path)
	return nil
}

// exitStatus is an error that makes chit exit with that status and no message.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// heartbeatEvery is how often chit run tells the server that its run is live.
const heartbeatEvery = 30 * time.Second

const runUsage = "usage: chit run [--name NAME] RUNTIME [SESSION|new] [ARGS...]"

// cmdRun runs a session of a coding agent runtime as a chit agent, whose ID is
// the session's ID. The server registers the session to the account on its
// first run. The run gets a new token, which the runtime gets as CHIT_TOKEN and
// which is revoked when the runtime exits. A session has at most one live run.
func cmdRun(ctx context.Context, args []string) error {
	// chit's own options come before the runtime; the ones after it are the runtime's.
	var name string
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "--name" && len(args) > 1:
			name, args = args[1], args[2:]
		case strings.HasPrefix(args[0], "--name="):
			name, args = strings.TrimPrefix(args[0], "--name="), args[1:]
		default:
			return errors.New(runUsage)
		}
	}
	if len(args) == 0 {
		return errors.New(runUsage)
	}
	rtName, args := args[0], args[1:]
	rt, ok := runtimes[rtName]
	if !ok {
		return fmt.Errorf("chit run can't start %q; it starts %s", rtName, runtimeNames())
	}
	var ref string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		ref, args = args[0], args[1:]
	}
	if arg := rt.reservedArg(args); arg != "" {
		return fmt.Errorf("chit run chooses the session itself, so don't pass %s; give a session after %s instead", arg, rtName)
	}
	chit, err := os.Executable()
	if err != nil {
		chit = "chit"
	}
	if args, err = rt.addHook(chit, args); err != nil {
		return err
	}
	if name != "" {
		var err error
		if name, err = normName("name", name); err != nil {
			return err
		}
	}

	c, err := accountClient()
	if err != nil {
		return err
	}
	var agents []Agent
	if err := c.do(ctx, "GET", "/v1/agents?all=1", nil, &agents); err != nil {
		return err
	}
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	s, exists, err := chooseSession(ref, rtName, rt, cwd, host, agents)
	if err != nil {
		return err
	}

	a := Agent{ID: s.ID, Runtime: rtName, Name: name, Title: s.Title, Host: host, Dir: s.Dir}
	var run struct{ Agent, Name, Token string }
	if err := c.do(ctx, "POST", "/v1/sessions", a, &run); err != nil {
		return err
	}
	agent := &client{url: c.url, token: run.Token}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := agent.do(ctx, "DELETE", "/v1/session", nil, nil); err != nil {
			fmt.Fprintf(os.Stderr, "chit: couldn't revoke %s's token: %v\n", agentLabel(run.Agent, run.Name), err)
		}
		if path, err := waitStatePath(run.Token); err == nil {
			os.Remove(path) // chit wait's state for this run, if it made any
		}
	}()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		heartbeat(agent, agentLabel(run.Agent, run.Name), rt.currentTitle, s.ID, s.Dir, stop)
		close(stopped)
	}()
	defer func() { close(stop); <-stopped }() // before the token is revoked

	cmd := exec.Command(rtName, append(rt.args(s.ID, exists), args...)...)
	cmd.Dir = s.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// The command must not get the account key, which could start any agent.
	cmd.Env = append(envWithout(os.Environ(), "CHIT_ACCOUNT_KEY", "CHIT_TOKEN"), "CHIT_TOKEN="+run.Token)

	// The terminal sends Ctrl-C and Ctrl-\ to the command as well as to chit,
	// so chit ignores them. Signals sent to chit alone are passed on.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	verb := "starting new"
	if exists {
		verb = "resuming"
	}
	fmt.Fprintf(os.Stderr, "chit: %s %s session %s in %s\n", verb, rt.title, agentLabel(run.Agent, run.Name), s.Dir)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		for sig := range sigs {
			if sig == syscall.SIGTERM || sig == syscall.SIGHUP {
				cmd.Process.Signal(sig)
			}
		}
	}()

	err = cmd.Wait()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return exitStatus(128 + int(ws.Signal()))
		}
		return exitStatus(exitErr.ExitCode())
	}
	return err
}

// chooseSession works out which session of rt to run, and whether it exists
// yet. ref is "new"; a session's ID, or a prefix of one; an agent's name; or ""
// to ask which of the sessions started in cwd to run.
func chooseSession(ref, rtName string, rt agentRuntime, cwd, host string, agents []Agent) (session, bool, error) {
	fresh := session{ID: newSessionID(), Dir: cwd}
	switch ref {
	case "new":
		return fresh, false, nil
	case "":
		s, ok, err := pickSession(rt, cwd, agents)
		if err != nil || !ok {
			return fresh, false, err
		}
		return s, true, nil
	}
	ref, err := normName("session", ref)
	if err != nil {
		return session{}, false, err
	}

	// An agent's name or ID, then the ID of a session saved here, then a prefix
	// of a registered agent's ID.
	var reg *Agent
	for i, a := range agents {
		if a.Name == ref || a.ID == ref {
			reg = &agents[i]
		}
	}
	if reg == nil && len(ref) >= minPrefix {
		switch found := rt.find(ref); len(found) {
		case 0:
		case 1:
			return found[0], true, nil
		default:
			var ids []string
			for _, s := range found {
				ids = append(ids, s.ID)
			}
			return session{}, false, fmt.Errorf("%d sessions have IDs starting with %s: %s", len(ids), ref, strings.Join(ids, ", "))
		}
		for i, a := range agents {
			if strings.HasPrefix(a.ID, ref) {
				if reg != nil {
					return session{}, false, fmt.Errorf("more than one agent has an ID starting with %s; give more of it", ref)
				}
				reg = &agents[i]
			}
		}
	}
	if reg == nil {
		return session{}, false, fmt.Errorf("no %s session or agent is named %s or has an ID starting with it", rt.title, ref)
	}
	if reg.Runtime != rtName {
		return session{}, false, fmt.Errorf("%s is a %s session, not %s", agentLabel(reg.ID, reg.Name), reg.Runtime, rtName)
	}
	if found := rt.find(reg.ID); len(found) == 1 {
		return found[0], true, nil
	}
	// Registered but not saved here: it runs on another host, or it never got
	// its first prompt and can start afresh with its ID.
	if reg.Host != host {
		return session{}, false, fmt.Errorf("session %s is on %s, not here", agentLabel(reg.ID, reg.Name), reg.Host)
	}
	return session{ID: reg.ID, Dir: reg.Dir, Title: reg.Title}, false, nil
}

const pickerSize = 9 // the most sessions pickSession offers

// pickSession asks which of rt's sessions started in dir to run, showing each
// one's title, age, chit status and last few messages. It returns false for a
// new session, which it also chooses if dir has no sessions yet.
func pickSession(rt agentRuntime, dir string, agents []Agent) (session, bool, error) {
	sessions, total := rt.sessions(dir, pickerSize)
	if len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "chit: no %s sessions in %s yet, so starting a new one\n", rt.title, dir)
		return session{}, false, nil
	}
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return session{}, false, errors.New("give a session to run, or new: chit can't ask which, because stdin isn't a terminal")
	}

	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.ID] = a
	}
	w := os.Stderr
	fmt.Fprintf(w, "%s sessions in %s:\n\n", rt.title, dir)
	for i, s := range sessions {
		var notes []string
		if a, ok := byID[s.ID]; ok {
			if a.Name != "" {
				notes = append(notes, a.Name)
			}
			if a.Running {
				notes = append(notes, "running")
			}
		}
		note := ""
		if len(notes) > 0 {
			note = "  [" + strings.Join(notes, ", ") + "]"
		}
		fmt.Fprintf(w, "%3d) %s  %-9s %s%s\n", i+1, shortID(s.ID), ago(s.Modified), truncate(cmp.Or(s.Title, "(untitled)"), 60), note)
		for _, line := range s.Recent {
			fmt.Fprintf(w, "       %s\n", line)
		}
	}
	if total > len(sessions) {
		fmt.Fprintf(w, "\n     %d older sessions aren't shown; run one with chit run RUNTIME ID\n", total-len(sessions))
	}
	fmt.Fprintf(w, "\n  n) a new session\n\n")

	in := bufio.NewReader(os.Stdin)
	for {
		choices := "1"
		if len(sessions) > 1 {
			choices = fmt.Sprintf("1-%d", len(sessions))
		}
		fmt.Fprintf(w, "Run which? [%s, n] ", choices)
		line, err := in.ReadString('\n')
		choice := strings.ToLower(strings.TrimSpace(line))
		if n, convErr := strconv.Atoi(choice); convErr == nil && n >= 1 && n <= len(sessions) {
			return sessions[n-1], true, nil
		}
		switch {
		case choice == "n" || choice == "new":
			return session{}, false, nil
		case choice == "q" || err != nil:
			fmt.Fprintln(w)
			return session{}, false, exitStatus(1)
		}
	}
}

// cmdHook handles a hook event from a runtime, read from stdin. chit run sets
// the runtime up to run it, and it prints what to tell the agent.
func cmdHook(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: chit hook RUNTIME, with the event on stdin")
	}
	rt, ok := runtimes[args[0]]
	if !ok {
		return fmt.Errorf("no runtime named %q", args[0])
	}
	c, err := agentClient()
	if err != nil {
		return nil // not in chit run, so there's nothing to do
	}
	input, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return err
	}
	if msg := rt.hook(ctx, c, input); msg != "" {
		fmt.Println(msg)
	}
	return nil
}

// heartbeat keeps a run live until stop is closed, telling the server the
// title of the session the run is in, id in dir to start with, whenever it
// changes, and once more when stop is closed. The server says which session the
// run is in, so heartbeat follows switches. It stops early if the server has
// revoked the run's token: the account's key was reset, or the run went quiet
// for so long that a new run of the session replaced it.
func heartbeat(agent *client, label string, title func(id, dir string) string, id, dir string, stop <-chan struct{}) {
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	var sent string
	for {
		final := false
		select {
		case <-stop:
			final = true
		case <-t.C:
		}
		var body any
		current := title(id, dir)
		if current != "" && current != sent {
			body = map[string]string{"agent": id, "title": current}
		}
		if final && body == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), heartbeatEvery)
		var r struct{ Agent, Dir string }
		err := agent.do(ctx, "POST", "/v1/session/heartbeat", body, &r)
		cancel()
		var he *httpError
		switch {
		case err == nil && r.Agent != "" && r.Agent != id:
			id, dir, sent = r.Agent, r.Dir, "" // the run switched sessions
		case err == nil && body != nil:
			sent = current
		case errors.As(err, &he) && he.status == http.StatusUnauthorized:
			fmt.Fprintf(os.Stderr, "\nchit: %s's token was revoked, so this run can't use chit any more\n", label)
			return
		}
		if final {
			return
		}
	}
}

func envWithout(env []string, names ...string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(names, name) {
			out = append(out, kv)
		}
	}
	return out
}

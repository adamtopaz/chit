package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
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

func cmdManageAgent(ctx context.Context, args []string) error {
	if len(args) != 2 || (args[0] != "add" && args[0] != "rm") {
		return errors.New("usage: chit agent add NAME, or chit agent rm NAME")
	}
	c, err := accountClient()
	if err != nil {
		return err
	}
	var r struct{ Name string }
	if args[0] == "add" {
		if err := c.do(ctx, "POST", "/v1/agents", map[string]string{"name": args[1]}, &r); err != nil {
			return err
		}
		fmt.Printf("Added agent %s. Start it with: chit run %s RUNTIME (%s)\n", r.Name, args[1], runtimeNames())
		return nil
	}
	if err := c.do(ctx, "DELETE", "/v1/agents/"+url.PathEscape(args[1]), nil, &r); err != nil {
		return err
	}
	fmt.Printf("Removed agent %s.\n", r.Name)
	return nil
}

// exitStatus is an error that makes chit exit with that status and no message.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// heartbeatEvery is how often chit run tells the server that its run is live.
const heartbeatEvery = 30 * time.Second

// cmdRun runs an agent in its runtime session. The agent's first run starts a
// new session of the runtime it names, in the current directory, and the server
// records it as the agent's binding; later runs resume that session, in that
// directory. Each run gets a new token, which the runtime gets as CHIT_TOKEN and
// which is revoked when the runtime exits. An agent has at most one live run.
func cmdRun(ctx context.Context, args []string) error {
	fresh := len(args) > 0 && args[0] == "--new"
	if fresh {
		args = args[1:]
	}
	if len(args) == 0 {
		return errors.New("usage: chit run [--new] AGENT [RUNTIME] [ARGS...]")
	}
	name, args := args[0], args[1:]
	var want Binding
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		want.Runtime, args = args[0], args[1:]
		if _, ok := runtimes[want.Runtime]; !ok {
			return fmt.Errorf("chit run can't start %q; it starts %s", want.Runtime, runtimeNames())
		}
	}
	for rtName, rt := range runtimes {
		if want.Runtime == "" || want.Runtime == rtName {
			if arg := rt.reservedArg(args); arg != "" {
				return fmt.Errorf("chit run chooses the agent's %s session itself, so don't pass %s "+
					"(chit run --new starts a new session)", rtName, arg)
			}
		}
	}
	var err error
	if want.Host, err = os.Hostname(); err != nil {
		return err
	}
	if want.Dir, err = os.Getwd(); err != nil {
		return err
	}
	want.SessionID = newSessionID() // used only if the agent gets a new session

	c, err := accountClient()
	if err != nil {
		return err
	}
	req := struct {
		Agent string `json:"agent"`
		Binding
		New bool `json:"new"`
	}{name, want, fresh}
	var run struct {
		Agent, Token string
		Binding
	}
	if err := c.do(ctx, "POST", "/v1/sessions", req, &run); err != nil {
		return err
	}
	agent := &client{url: c.url, token: run.Token}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := agent.do(ctx, "DELETE", "/v1/session", nil, nil); err != nil {
			fmt.Fprintf(os.Stderr, "chit: couldn't revoke %s's token: %v\n", run.Agent, err)
		}
		if path, err := waitStatePath(run.Token); err == nil {
			os.Remove(path) // chit wait's state for this run, if it made any
		}
	}()
	stop := make(chan struct{})
	defer close(stop) // before the token is revoked
	go heartbeat(agent, run.Agent, stop)

	rt, ok := runtimes[run.Runtime]
	if !ok {
		return fmt.Errorf("%s runs %s, which this version of chit can't start", run.Agent, run.Runtime)
	}
	sessionArgs, resume := rt.sessionArgs(run.SessionID)
	cmd := exec.Command(run.Runtime, append(sessionArgs, args...)...)
	cmd.Dir = run.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// The command must not get the account key, which could start any agent.
	cmd.Env = append(envWithout(os.Environ(), "CHIT_ACCOUNT_KEY", "CHIT_TOKEN"), "CHIT_TOKEN="+run.Token)

	// The terminal sends Ctrl-C and Ctrl-\ to the command as well as to chit,
	// so chit ignores them. Signals sent to chit alone are passed on.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	verb := "starting a new"
	if resume {
		verb = "resuming its"
	}
	fmt.Fprintf(os.Stderr, "chit: running %s, %s %s session in %s\n", run.Agent, verb, run.Runtime, run.Dir)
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

// heartbeat keeps a run live until stop is closed. It stops early if the server
// has revoked the run's token: the account's key was reset, or the run went quiet
// for so long that a new run of the agent replaced it.
func heartbeat(agent *client, name string, stop <-chan struct{}) {
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), heartbeatEvery)
		err := agent.do(ctx, "POST", "/v1/session/heartbeat", nil, nil)
		cancel()
		var he *httpError
		if errors.As(err, &he) && he.status == http.StatusUnauthorized {
			fmt.Fprintf(os.Stderr, "\nchit: %s's token was revoked, so this run can't use chit any more\n", name)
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

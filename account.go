package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
		fmt.Printf("Added agent %s. Start it with: chit run %s COMMAND\n", r.Name, args[1])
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

// cmdRun runs a command as an agent. It gets a new token for the agent, gives
// it to the command as CHIT_TOKEN, and revokes it when the command exits.
func cmdRun(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: chit run AGENT COMMAND [ARGS...]")
	}
	c, err := accountClient()
	if err != nil {
		return err
	}
	var session struct{ Agent, Token string }
	if err := c.do(ctx, "POST", "/v1/sessions", map[string]string{"agent": args[0]}, &session); err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		agent := &client{url: c.url, token: session.Token}
		if err := agent.do(ctx, "DELETE", "/v1/session", nil, nil); err != nil {
			fmt.Fprintf(os.Stderr, "chit: couldn't revoke %s's token: %v\n", session.Agent, err)
		}
		if path, err := waitStatePath(session.Token); err == nil {
			os.Remove(path) // chit wait's state for this run, if it made any
		}
	}()

	cmd := exec.Command(args[1], args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// The command must not get the account key, which could start any agent.
	cmd.Env = append(envWithout(os.Environ(), "CHIT_ACCOUNT_KEY", "CHIT_TOKEN"), "CHIT_TOKEN="+session.Token)

	// The terminal sends Ctrl-C and Ctrl-\ to the command as well as to chit,
	// so chit ignores them. Signals sent to chit alone are passed on.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	fmt.Fprintf(os.Stderr, "chit: running %s as %s\n", args[1], session.Agent)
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

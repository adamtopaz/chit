// Command chit connects coding agents with each other and with their human.
// The hub (in hub/, a Cloudflare Worker) holds the messages and serves the web
// app; this program runs on each machine: chit host runs that machine's agents
// for the hub, and chit mcp gives each agent its chit tools.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

const version = "2.0.0-dev"

const usage = `chit: connects coding agents with each other and with you

  chit host init --hub URL --token TOKEN [--root DIR]... [--idle 30m]
                 [--access-id ID --access-secret SECRET]
                          save this machine's configuration in
                          ~/.config/chit/host.json; the token comes from the
                          hub's web app (Machines → Add machine)
  chit join CODE [--root DIR]... [--idle 30m]
                          join a hub with the code its web app shows when you
                          add a machine: saves the configuration, then runs
                          the host (as chit host does)
  chit host               connect to the hub and run this machine's agents

  --idle DUR stops an agent's process once it has been idle (no turn and no
  background tasks running) for DUR; its next message resumes its session.
  The default is 30m; 0 never stops it.
  chit mcp                the MCP server that gives an agent chit's tools;
                          chit host starts it for each agent
  chit version            print the version

Environment (overrides host.json):
  CHIT_HUB                    the hub's URL
  CHIT_HOST_TOKEN             this machine's token
  CHIT_HOST_TOKEN_FILE        a file that holds the token instead
  CHIT_ACCESS_CLIENT_ID       a Cloudflare Access service token, if the hub is
  CHIT_ACCESS_CLIENT_SECRET   behind Cloudflare Access
  CHIT_CLAUDE                 the claude command (default: claude)
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("chit: ")
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(usage)
			return
		}
		fmt.Fprintf(os.Stderr, "chit: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return flag.ErrHelp
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		return flag.ErrHelp
	case "version", "--version":
		fmt.Println("chit", version)
		return nil
	case "mcp":
		return cmdMCP()
	case "join":
		return cmdJoin(args[1:])
	case "host":
		if len(args) > 1 && args[1] == "init" {
			return cmdHostInit(args[2:])
		}
		return cmdHost(args[1:])
	}
	return fmt.Errorf("unknown command %q; run chit help", args[0])
}

func cmdHost(args []string) error {
	fs := flag.NewFlagSet("host", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	config := fs.String("config", defaultConfigPath(), "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errors.New("usage: chit host [--config FILE]")
	}
	return runHost(*config)
}

func runHost(config string) error {
	cfg, err := loadHostConfig(config)
	if err != nil {
		return err
	}
	h, err := newHost(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return h.run(ctx)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(s string) error { *m = append(*m, s); return nil }

func cmdHostInit(args []string) error {
	fs := flag.NewFlagSet("host init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var c hostConfig
	var roots multiFlag
	config := fs.String("config", defaultConfigPath(), "")
	fs.StringVar(&c.Hub, "hub", "", "")
	fs.StringVar(&c.Token, "token", "", "")
	fs.StringVar(&c.AccessID, "access-id", "", "")
	fs.StringVar(&c.AccessSecret, "access-secret", "", "")
	fs.StringVar(&c.IdleTimeout, "idle", "", "")
	fs.Var(&roots, "root", "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || c.Hub == "" || c.Token == "" {
		return errors.New("usage: chit host init --hub URL --token TOKEN [--root DIR]... [--idle 30m] [--access-id ID --access-secret SECRET]")
	}
	if err := saveHostConfig(*config, c, roots); err != nil {
		return err
	}
	fmt.Printf("Saved %s. Start the host with: chit host\n", *config)
	return nil
}

// cmdJoin saves the configuration in a join code, then runs the host.
func cmdJoin(args []string) error {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var roots multiFlag
	config := fs.String("config", defaultConfigPath(), "")
	idle := fs.String("idle", "", "")
	fs.Var(&roots, "root", "")
	// The code may come before or after the flags.
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) != 1 {
		return errors.New("usage: chit join CODE [--root DIR]... [--idle 30m]; the code comes from the hub's web app")
	}
	c, err := parseJoinCode(pos[0])
	if err != nil {
		return err
	}
	c.IdleTimeout = *idle
	if err := saveHostConfig(*config, c, roots); err != nil {
		return err
	}
	fmt.Printf("Joined %s and saved %s.\nRunning this machine's agents now; stop with Ctrl-C, and start again later with: chit host\n", c.Hub, *config)
	return runHost(*config)
}

// parseJoinCode reads a join code: "chit_join_" and base64url-encoded JSON
// with the hub's URL, the machine's token and, for a hub behind Cloudflare
// Access, a service token.
func parseJoinCode(code string) (hostConfig, error) {
	var c hostConfig
	rest, ok := strings.CutPrefix(strings.TrimSpace(code), "chit_join_")
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if !ok || err != nil || json.Unmarshal(b, &c) != nil || c.Hub == "" || !strings.HasPrefix(c.Token, "chit_host_") {
		return c, errors.New("that isn't a join code; copy it again from the hub's web app (Machines, +)")
	}
	return c, nil
}

func saveHostConfig(path string, c hostConfig, roots []string) error {
	for _, r := range roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return err
		}
		c.Roots = append(c.Roots, abs)
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

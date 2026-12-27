// Command chit connects coding agents with each other and with their human.
// The hub (in hub/, a Cloudflare Worker) holds the messages and serves the web
// app; this program runs on each machine: chit host runs that machine's agents
// for the hub, and chit mcp gives each agent its chit tools.
package main

import (
	"context"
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
	"time"
)

const usage = `chit: connects coding agents with each other and with you

  chit host [--root DIR]... [--idle DUR] [--config FILE] [--auto-update]
              connect to the hub and run this machine's agents. The first
              time, it asks for the join code that the hub's web app shows
              when you add a machine (Machines, +), and saves this machine's
              configuration in ~/.config/chit/host.json. It reads the code
              without echoing it, or from standard input if that isn't a
              terminal; never pass it as an argument.
              --root limits the folders agents may run in (default: your
              home). --idle stops an agent's process once it has been idle,
              with no turn or background task running, for DUR (default 5m;
              0 never); its next message resumes its session. Both are
              saved in the configuration.
              --auto-update, when systemd runs chit host as a service, keeps
              it on the hub's release: when the hub runs a newer chit and the
              agents are idle, it builds that with Nix (from
              github:adamtopaz/chit, or --update-from FLAKE) and runs it in
              its place. A host started by hand never updates itself.
  chit mcp    the MCP server that gives an agent chit's tools; chit host
              starts it for each agent
  chit version

Environment:
  CHIT_JOIN_FILE   a file that holds the join code, for running chit host as a
                   service; it's read each time, and chit doesn't write it
  CHIT_HUB         the hub's URL, if it isn't the one in the join code
  CHIT_CLAUDE      the claude command (default: claude)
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

// errSecretArg refuses a join code or token on the command line, where every
// process of the same user, agents included, can read it, and where it stays
// in the shell's history.
var errSecretArg = errors.New("don't pass a join code or token as an argument: other processes, agents included, " +
	"can read it, and it stays in your shell history. Run chit host and paste the code when it asks")

func run(args []string) error {
	for _, a := range args {
		if strings.Contains(a, "chit_join_") || strings.Contains(a, "chit_host_") || strings.Contains(a, "chit_agent_") {
			return errSecretArg
		}
	}
	if len(args) == 0 {
		return flag.ErrHelp
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		return flag.ErrHelp
	case "version", "--version":
		fmt.Println("chit", versionString())
		return nil
	case "mcp":
		return cmdMCP()
	case "join":
		return errors.New("chit join is gone: run chit host, and paste the join code when it asks")
	case "host":
		if len(args) > 1 && args[1] == "init" {
			return errors.New("chit host init is gone: run chit host, and paste the join code when it asks")
		}
		return cmdHost(args[1:])
	}
	return fmt.Errorf("unknown command %q; run chit help", args[0])
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(s string) error { *m = append(*m, s); return nil }

func cmdHost(args []string) error {
	fs := flag.NewFlagSet("host", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var roots multiFlag
	config := fs.String("config", defaultConfigPath(), "")
	idle := fs.String("idle", "", "")
	auto := fs.Bool("auto-update", false, "")
	from := fs.String("update-from", defaultUpdateFlake, "")
	fs.Var(&roots, "root", "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errors.New("usage: chit host [--root DIR]... [--idle DUR] [--config FILE] [--auto-update]; run chit help")
	}
	var upd *updater
	onTrial := false // this chit is a new build, proving itself
	if *auto {
		if !underSystemd() {
			log.Print("--auto-update works only when systemd runs chit host, as a service: this host won't update itself")
		} else {
			upd = newUpdater(*from)
			onTrial = upd.checkTrial()
			// Start on an earlier update's build, if it's newer than this
			// and hasn't failed here.
			if path := upd.latest(); path != "" && !onTrial {
				log.Printf("running the newer chit an earlier update built: %s", path)
				if err := upd.try(path); err != nil {
					return err
				}
				return syscall.Exec(path, append([]string{path}, os.Args[1:]...), os.Environ())
			}
		}
	}
	cfg, err := setupHost(*config, roots, *idle, os.Stdin)
	if err != nil {
		return err
	}
	h, err := newHost(cfg)
	if err != nil {
		return err
	}
	h.upd = upd
	setupScopes()
	go cleanPacks()
	base, restart := context.WithCancel(context.Background())
	defer restart()
	ctx, stop := signal.NotifyContext(base, os.Interrupt, syscall.SIGTERM)
	defer stop()
	next := make(chan string, 1)
	if onTrial {
		// The build passes its trial once it has been up, connected, for a
		// while, or if it shuts down cleanly after connecting.
		go func() {
			select {
			case <-h.synced:
			case <-ctx.Done():
				return
			}
			select {
			case <-time.After(trialTime):
				upd.passed()
			case <-ctx.Done():
			}
		}()
		defer func() {
			select {
			case <-h.synced:
				upd.passed()
			default:
			}
		}()
	}
	if upd != nil {
		upd.report = func(state, note string, busy []string) {
			h.send(map[string]any{"type": "update_state", "state": state, "note": note, "busy": busy})
		}
		go func() {
			if path := upd.run(ctx, h.busyAgents); path != "" {
				// Disconnect and stop the agents (run returns once it has),
				// then run the new chit in this process's place; first, the
				// hub hears that it's updating.
				h.closing.Store(true)
				h.flush(3 * time.Second)
				next <- path
				restart()
			}
		}()
	}
	if err := h.run(ctx); err != nil {
		return err
	}
	select {
	case path := <-next:
		if err := upd.try(path); err != nil {
			return err
		}
		return syscall.Exec(path, append([]string{path}, os.Args[1:]...), os.Environ())
	default:
		return nil
	}
}

// setupHost loads the configuration at path, asking for a join code on in if
// the machine hasn't joined a hub, and applies and saves the --root and
// --idle flags.
func setupHost(path string, roots []string, idle string, in *os.File) (hostConfig, error) {
	cfg, err := loadHostConfig(path)
	changed := false
	if errors.Is(err, errNoCredentials) {
		j, jerr := readJoinCode(in, "Paste the join code from the hub's web app (input is hidden): ")
		if jerr != nil {
			return cfg, jerr
		}
		cfg.join(j)
		changed, err = true, nil
	}
	if err != nil {
		return cfg, err
	}
	if len(roots) > 0 {
		cfg.Roots = nil
		for _, r := range roots {
			abs, err := filepath.Abs(r)
			if err != nil {
				return cfg, err
			}
			cfg.Roots = append(cfg.Roots, abs)
		}
		changed = true
	}
	if idle != "" {
		cfg.IdleTimeout, changed = idle, true
	}
	if changed && cfg.joinFile == "" {
		if err := cfg.save(); err != nil {
			return cfg, err
		}
		fmt.Fprintf(os.Stderr, "chit: saved this machine's configuration in %s\n", cfg.path)
	}
	return cfg, nil
}

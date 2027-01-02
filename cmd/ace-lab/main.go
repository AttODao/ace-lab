// Command ace-lab is the single production binary implementing init, daemon, ctl (ace-ctl),
// migrate (ace-migrate), check-config, and serve --fixture.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/AttODao/ace-lab/internal/migrate"
	"github.com/AttODao/ace-lab/internal/procutil"
)

type cliCommand struct {
	Name    string
	Summary string
	Run     func(args []string, stdin io.Reader, stdout, stderr io.Writer) error
}

func topLevelCommands() []cliCommand {
	return []cliCommand{
		{
			Name:    "init",
			Summary: "Initialize configuration templates, core.db, blobs, and knowledge dirs",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return cmdInit(args, stdout)
			},
		},
		{
			Name:    "daemon",
			Summary: "Run the ace-lab daemon (HTTP/WS, ipc.sock, optional compat listener)",
			Run: func(args []string, _ io.Reader, stdout, stderr io.Writer) error {
				return cmdDaemon(args, stdout, stderr)
			},
		},
		{
			Name:    "ctl",
			Summary: "Control CLI and ACP hooks (symlink: ace-ctl)",
			Run:     cmdCtl,
		},
		{
			Name:    "migrate",
			Summary: "Legacy archive migration commands (symlink: ace-migrate)",
			Run: func(args []string, _ io.Reader, stdout, stderr io.Writer) error {
				return cmdMigrate(args, stdout, stderr)
			},
		},
		{
			Name:    "check-config",
			Summary: "Validate TOML configs, inheritance, globs, and knowledge budgets",
			Run: func(args []string, _ io.Reader, stdout, stderr io.Writer) error {
				return cmdCheckConfig(args, stdout, stderr)
			},
		},
		{
			Name:    "serve",
			Summary: "Boot an isolated fixture server dynamically seeded from config.toml (--fixture)",
			Run: func(args []string, _ io.Reader, stdout, stderr io.Writer) error {
				return cmdServe(args, stdout, stderr)
			},
		},
	}
}

func dispatchCommand(cmds []cliCommand, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (bool, error) {
	for _, c := range cmds {
		if c.Name == name {
			return true, c.Run(args, stdin, stdout, stderr)
		}
	}
	return false, nil
}

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 1
	}
	base := filepath.Base(args[0])
	rest := args[1:]

	var cmd string
	switch base {
	case "ace-ctl":
		cmd = "ctl"
	case "ace-migrate":
		cmd = "migrate"
	default:
		if len(rest) == 0 {
			printUsage(stderr)
			return 1
		}
		cmd = rest[0]
		rest = rest[1:]
	}

	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		printUsage(stdout)
		return 0
	}
	if cmd == "__sandbox-exec" || cmd == procutil.DefaultTrampolineArg {
		if err := procutil.RunLandlockTrampoline(rest); err != nil {
			if _, werr := fmt.Fprintf(stderr, "ace-lab: %v\n", err); werr != nil {
				return 1
			}
			return 1
		}
		return 0
	}

	found, err := dispatchCommand(topLevelCommands(), cmd, rest, stdin, stdout, stderr)
	if !found {
		if _, werr := fmt.Fprintf(stderr, "ace-lab: unknown command %q\n", cmd); werr != nil {
			return 1
		}
		printUsage(stderr)
		return 1
	}
	if err != nil {
		if _, werr := fmt.Fprintf(stderr, "ace-lab: %v\n", err); werr != nil {
			return 1
		}
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	if _, err := fmt.Fprintln(w, "Usage: ace-lab <command> [flags]\n\nCommands:"); err != nil {
		return
	}
	for _, c := range topLevelCommands() {
		if _, err := fmt.Fprintf(w, "  %-15s %s\n", c.Name, c.Summary); err != nil {
			return
		}
	}
}

func cmdMigrate(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		if _, err := fmt.Fprintln(stderr, "Usage: ace-migrate import-hermes [flags]"); err != nil {
			return err
		}
		return errors.New("migrate requires a subcommand: import-hermes")
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		if _, err := fmt.Fprintln(stdout, "Usage: ace-migrate import-hermes [flags]"); err != nil {
			return err
		}
		return nil
	}
	switch args[0] {
	case "import-hermes":
		return migrate.RunCLI(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown migrate subcommand %q", args[0])
	}
}

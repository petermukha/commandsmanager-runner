//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/petermukha/commandsmanager-runner/internal/runner"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, runner.ErrUncertain) || errors.Is(err, runner.ErrCredential) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("commandsmanager-runner", flag.ContinueOnError)
	dir := flags.String("state-dir", "/var/lib/commandsmanager-runner", "absolute path to the private state directory")
	dev := flags.Bool("dev", false, "use the local development API")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: commandsmanager-runner [options] <enroll|run|status|version|actions|history|reconcile>")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return errors.New("a command is required")
	}
	command, args := flags.Arg(0), flags.Args()[1:]
	if command == "version" && len(args) == 0 {
		version := "(devel)"
		var revision, dirty string
		if info, ok := debug.ReadBuildInfo(); ok {
			version = info.Main.Version
			for _, setting := range info.Settings {
				if setting.Key == "vcs.revision" {
					revision = " " + setting.Value
				}
				if setting.Key == "vcs.modified" && setting.Value == "true" {
					dirty = " (modified)"
				}
			}
		}
		fmt.Println(version + revision + dirty)
		return nil
	}

	state, err := runner.OpenState(*dir, command == "enroll")
	if err != nil {
		return err
	}
	switch command {
	case "enroll":
		options := flag.NewFlagSet("enroll", flag.ContinueOnError)
		origin := options.String("api", "", "configured HTTPS API origin")
		if err := parse(options, args); err != nil {
			return err
		}
		info, err := os.Stdin.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice != 0 ||
			(info.Mode().IsRegular() && info.Mode().Perm()&0077 != 0) {
			return errors.New("provide the enrollment credential through a protected file or pipe on stdin")
		}
		identity, err := state.Enroll(ctx, *origin, *dev, os.Stdin)
		if err != nil {
			return err
		}
		return printJSON(struct {
			RunnerID    string `json:"runnerId"`
			WorkspaceID string `json:"workspaceId"`
		}{identity.RunnerID, identity.WorkspaceID})
	case "run", "status", "history":
		if len(args) != 0 {
			return errors.New("unexpected command argument")
		}
		switch command {
		case "run":
			return state.Run(ctx, *dev, os.Stderr)
		case "status":
			status, err := state.Status()
			if err != nil {
				return err
			}
			return printJSON(status)
		case "history":
			history, err := state.History()
			if err != nil {
				return err
			}
			return printJSON(history)
		}
	case "actions":
		return actions(ctx, state, args)
	case "reconcile":
		options := flag.NewFlagSet("reconcile", flag.ContinueOnError)
		job := options.String("job", "", "uncertain job ID after verifying process cleanup")
		if err := parse(options, args); err != nil {
			return err
		}
		return state.Reconcile(*job)
	}
	return errors.New("unknown command")
}

func actions(ctx context.Context, state *runner.State, args []string) error {
	if len(args) == 0 {
		return errors.New("specify actions list, review, approve or revoke")
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return errors.New("unexpected list argument")
		}
		list, err := state.Actions()
		if err != nil {
			return err
		}
		return printJSON(list)
	case "review":
		if os.Geteuid() == 0 {
			return errors.New("review as the enrolled service user; use the installed cm-runner command")
		}
		flags := flag.NewFlagSet("actions review", flag.ContinueOnError)
		shell := flags.String("shell", "sh", "shell for the displayed batch")
		dir := flags.String("directory", "", "working directory (default: private work directory)")
		timeout := flags.Int("timeout", 30, "execution timeout in seconds")
		importPath := flags.String("import", "", "optional local YAML approval plan")
		if err := parse(flags, args[1:]); err != nil {
			return err
		}
		tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
		if err != nil {
			return errors.New("action review requires an interactive terminal")
		}
		defer tty.Close()
		return state.Review(ctx, runner.ReviewOptions{Shell: *shell, Directory: *dir, TimeoutSeconds: *timeout, Import: *importPath}, tty, tty)
	case "approve":
		options := flag.NewFlagSet("actions approve", flag.ContinueOnError)
		action := options.String("action", "", "action ID")
		revision := options.String("revision", "", "exact action revision")
		script := options.String("script", "", "absolute path to the reviewed local script")
		shell := options.String("shell", "", "sh or bash")
		dir := options.String("directory", "", "absolute working directory")
		seconds := options.Int("timeout", 30, "execution timeout in seconds")
		if err := parse(options, args[1:]); err != nil {
			return err
		}
		approval, err := state.Approve(runner.ActionRef{ActionID: *action, Revision: *revision}, *script, *shell, *dir, *seconds)
		if err != nil {
			return err
		}
		return printJSON(approval)
	case "revoke":
		options := flag.NewFlagSet("actions revoke", flag.ContinueOnError)
		action := options.String("action", "", "action ID")
		if err := parse(options, args[1:]); err != nil {
			return err
		}
		return state.Revoke(*action)
	default:
		return errors.New("unknown action operation")
	}
}

func parse(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected command argument")
	}
	return nil
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/buildinfo"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/fsutil"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/server"
	"github.com/joaovescudero/drover/internal/worker"
	"github.com/joaovescudero/drover/internal/workspace"
)

func signalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	path := fs.String("c", "server.yaml", "config file")
	fs.Parse(args)
	cfg, err := server.LoadConfig(*path)
	if err != nil {
		return err
	}
	cfg.Version = buildinfo.Version()
	s, err := server.New(cfg, logger())
	if err != nil {
		return err
	}
	ctx, cancel := signalCtx()
	defer cancel()
	return s.Run(ctx)
}

func runWorker(args []string) error {
	fs := flag.NewFlagSet("worker", flag.ExitOnError)
	path := fs.String("c", "worker.yaml", "config file")
	fs.Parse(args)
	cfg, err := worker.LoadConfig(*path)
	if err != nil {
		return err
	}
	w, err := worker.New(cfg, logger())
	if err != nil {
		return err
	}
	ctx, cancel := signalCtx()
	defer cancel()
	return w.Run(ctx)
}

func validate(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: validate <projects-dir>")
	}
	ids, err := engine.ProjectIDs(args[0])
	if err != nil {
		return err
	}
	bad := 0
	for _, id := range ids {
		b, err := engine.LoadProject(args[0], id)
		var lint *engine.LintError
		if errors.As(err, &lint) {
			bad++
			fmt.Printf("✗ %s: template problems:\n  %s\n", id, strings.Join(lint.Problems, "\n  "))
			continue
		}
		if err != nil {
			bad++
			fmt.Printf("✗ %s: %v\n", id, err)
			continue
		}
		names := make([]string, 0, len(b.Workflows))
		for n := range b.Workflows {
			names = append(names, n)
		}
		sort.Strings(names)
		auto := ""
		if b.Project.Autopilot.Enabled {
			auto = " autopilot=on"
		}
		fmt.Printf("✓ %s (%s) tracker=%s repos=%d workflows=%s version=%s%s\n", b.Project.ID, b.Project.Name,
			b.Project.Tracker.Type, len(b.Project.Repos), strings.Join(names, ","), b.Version, auto)
	}
	if bad > 0 {
		return fmt.Errorf("%d invalid project(s)", bad)
	}
	return nil
}

func login(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	cfgPath := fs.String("c", "", "worker.yaml: its data_dir, and the project's ai.config_dir and ai.binary from the control plane")
	dataDir := fs.String("data-dir", "", "worker data dir (default: worker.yaml's with -c, else "+worker.DefaultDataDir+")")
	setupToken := fs.Bool("setup-token", false, "run `claude setup-token` (long-lived token for headless hosts) instead of interactive login")
	bin := fs.String("binary", "", "claude binary (default: the project's ai.binary, else "+agent.DefaultBinary+")")
	remote := fs.Bool("remote", false, "log in on a worker through the control plane (DROVER_URL, DROVER_TOKEN); needs --worker")
	wk := fs.String("worker", "", "with --remote: the worker that runs claude")
	mode := fs.String("mode", "", "with --remote: setup_token (default, long-lived token in the project's .env) or login")
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: login <project> [-c worker.yaml] | login <project> --remote --worker <id> [--mode setup_token|login]")
	}
	project := args[0]
	fs.Parse(args[1:])
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if err := checkLoginFlags(set, *remote, *wk); err != nil {
		return err
	}
	if *remote {
		return loginRemoteMain(project, *wk, *mode)
	}
	dir := worker.DefaultDataDir
	var ai config.AIConfig
	if *cfgPath != "" {
		wc, err := worker.LoadConfig(*cfgPath)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		b, err := worker.ProjectBundle(ctx, wc, project)
		if err != nil {
			return fmt.Errorf("project %s config: %w", project, err)
		}
		if b.Project.AI.Provider != config.ProviderClaudeCode {
			return fmt.Errorf("project %s uses ai.provider %s: nothing to log in", project, b.Project.AI.Provider)
		}
		dir, ai = wc.DataDir, b.Project.AI
	}
	dir = fsutil.ExpandHome(cmp.Or(*dataDir, dir))
	ai.Binary = cmp.Or(*bin, ai.Binary)
	cargs := []string{"/login"}
	if *setupToken {
		cargs = []string{"setup-token"}
		fmt.Printf("Store the printed token as CLAUDE_OAUTH_TOKEN=... in %s and set ai.oauth_token: secret:CLAUDE_OAUTH_TOKEN\n",
			secrets.File(dir, project))
	}
	c, cfgDir, err := agent.LoginCommand(ai, workspace.NewLayout(dir, project), cargs...)
	if err != nil {
		return err
	}
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	fmt.Printf("Logging %s in with CLAUDE_CONFIG_DIR=%s\n", project, cfgDir)
	return c.Run()
}

func checkLoginFlags(set map[string]bool, remote bool, worker string) error {
	if !remote {
		if set["worker"] || set["mode"] {
			return fmt.Errorf("--worker and --mode need --remote")
		}
		return nil
	}
	var bad []string
	for _, f := range []string{"c", "data-dir", "binary", "setup-token"} {
		if set[f] {
			bad = append(bad, "-"+f)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("--remote cannot be combined with %s (the worker uses its own config; use --mode setup_token)", strings.Join(bad, ", "))
	}
	if worker == "" {
		return fmt.Errorf("--remote needs --worker <id>")
	}
	return nil
}

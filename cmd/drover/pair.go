package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/fsutil"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/worker"
)

const pairUsage = "pair <server-url> <code> [-c ~/.drover/worker.yaml] [--force]"

func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

type pairedWorkerYAML struct {
	Server   string   `yaml:"server"`
	Token    string   `yaml:"token"`
	Name     string   `yaml:"name"`
	Projects []string `yaml:"projects,flow"`
	DataDir  string   `yaml:"data_dir"`
}

func pairCmd(ctx context.Context, args []string, out io.Writer) error {
	fset := flag.NewFlagSet("pair", flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	cfgPath := fset.String("c", "~/.drover/worker.yaml", "worker.yaml to write")
	force := fset.Bool("force", false, "overwrite an existing worker.yaml and worker.token")
	pos, err := parseInterspersed(fset, args)
	if err != nil || len(pos) != 2 {
		return fmt.Errorf("usage: %s", pairUsage)
	}
	serverURL, code := strings.TrimRight(pos[0], "/"), pos[1]
	if !strings.HasPrefix(serverURL, "http://") && !strings.HasPrefix(serverURL, "https://") {
		return fmt.Errorf("server url must start with http:// or https://")
	}
	path, err := filepath.Abs(fsutil.ExpandHome(*cfgPath))
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tokPath := filepath.Join(dir, "worker.token")
	if !*force {
		for _, p := range []string{path, tokPath} {
			if _, err := os.Stat(p); err == nil {
				return fmt.Errorf("%s already exists; pass --force to overwrite it (the code was not used)", p)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	host, _ := os.Hostname()
	res, err := client.Pair(ctx, serverURL, protocol.PairRedeemRequest{Code: code, Hostname: host, OS: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(tokPath, []byte(res.Token+"\n"), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", tokPath, err)
	}
	b, err := yaml.Marshal(pairedWorkerYAML{Server: serverURL, Token: "file:" + tokPath, Name: res.WorkerID,
		Projects: append([]string{}, res.Projects...), DataDir: worker.DefaultDataDir})
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(path, b, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	projects := strings.Join(res.Projects, ",")
	if projects == "" {
		projects = "none yet (assign them with drover workers " + res.WorkerID + " --set projects=...)"
	}
	fmt.Fprintf(out, "paired as %s (projects: %s)\nwrote %s and %s\nnext: drover worker -c %s\n", res.WorkerID, projects, path, tokPath, path)
	return nil
}

func workersPairCLI(ctx context.Context, c *client.Client, args []string) error {
	fset := flag.NewFlagSet("workers pair", flag.ContinueOnError)
	projects := fset.String("projects", "", "comma-separated projects the worker serves")
	ttl := fset.String("ttl", "", "how long the code is valid (default 10m, 1m to 1h)")
	pos, err := parseInterspersed(fset, args)
	if err != nil || len(pos) != 1 {
		return fmt.Errorf("usage: workers pair <id> [--projects a,b] [--ttl 10m]")
	}
	req := protocol.PairingRequest{WorkerID: pos[0], Projects: []string{}, TTL: *ttl}
	for _, p := range strings.Split(*projects, ",") {
		if p = strings.TrimSpace(p); p != "" {
			req.Projects = append(req.Projects, p)
		}
	}
	res, err := c.CreatePairing(ctx, req)
	if err != nil {
		return err
	}
	fmt.Printf("pairing code for %s: %s\nexpires %s (single use)\non the new host run:\n\n  drover pair %s %s\n\n",
		res.WorkerID, res.Code, localTime(res.ExpiresAt), c.Base, res.Code)
	return nil
}

func workersPairingsCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, args []string) error {
	if len(args) > 0 {
		if args[0] != "cancel" || len(args) != 2 {
			return fmt.Errorf("usage: workers pairings [cancel <pairing-id>]")
		}
		if err := c.CancelPairing(ctx, args[1]); err != nil {
			return err
		}
		fmt.Fprintf(tw, "cancelled pairing %s\n", args[1])
		return nil
	}
	ps, err := c.Pairings(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(tw, "ID\tWORKER\tPROJECTS\tEXPIRES\tATTEMPTS\tCREATED")
	for _, p := range ps {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", p.ID, p.WorkerID, dash(strings.Join(p.Projects, ",")),
			localTime(p.ExpiresAt), p.Attempts, localTime(p.CreatedAt))
	}
	return nil
}

func workersRevokeCLI(ctx context.Context, c *client.Client, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: workers revoke <id>")
	}
	if err := c.RevokeWorkerToken(ctx, args[0]); err != nil {
		return err
	}
	fmt.Printf("revoked %s: its next request gets 401; pair it again with drover workers pair %s\n", args[0], args[0])
	return nil
}

func pairMain(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return pairCmd(ctx, args, os.Stdout)
}

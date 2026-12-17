package main

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/fsutil"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/worker"
)

const secretsUsage = `usage:
  secrets request <dst-project> --from <src-worker>/<src-project> [--only K1,K2] [--force|--merge] [-c worker.yaml]
  secrets pending [-c worker.yaml]
  secrets send <transfer-id> [--yes] [-c worker.yaml]`

const (
	defaultWorkerConfig = "~/.drover/worker.yaml"
	secretsMaxPayload   = 256 << 10
	expiryMargin        = time.Minute
)

type secretsIO struct {
	in   io.Reader
	out  io.Writer
	tty  bool
	poll time.Duration
}

func secretsMain(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return secretsCmd(ctx, args, secretsIO{in: os.Stdin, out: os.Stdout, tty: isTerminal(os.Stdin), poll: 2 * time.Second})
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func secretsCmd(ctx context.Context, args []string, sio secretsIO) error {
	if len(args) == 0 {
		return errors.New(secretsUsage)
	}
	switch args[0] {
	case "request":
		return secretsRequest(ctx, args[1:], sio)
	case "pending":
		return secretsPending(ctx, args[1:], sio)
	case "send":
		return secretsSend(ctx, args[1:], sio)
	}
	return errors.New(secretsUsage)
}

func workerAPI(path string) (*worker.Config, *client.Client, error) {
	cfg, err := worker.LoadConfig(fsutil.ExpandHome(path))
	if err != nil {
		return nil, nil, err
	}
	api, err := cfg.APIClient()
	if err != nil {
		return nil, nil, err
	}
	return cfg, api, nil
}

func splitKeys(s string) []string {
	out := []string{}
	for _, k := range strings.Split(s, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}

func keysLabel(keys []string) string {
	if len(keys) == 0 {
		return "all"
	}
	return strings.Join(keys, ",")
}

func transferMeta(t protocol.SecretTransfer) secrets.TransferMeta {
	return secrets.TransferMeta{ID: t.ID, SrcWorker: t.SrcWorker, SrcProject: t.SrcProject, DstWorker: t.DstWorker, DstProject: t.DstProject, Keys: t.Keys}
}

type requestMode int

const (
	modeNew requestMode = iota
	modeForce
	modeMerge
)

func secretsRequest(ctx context.Context, args []string, sio secretsIO) error {
	fset := flag.NewFlagSet("secrets request", flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	cfgPath := fset.String("c", defaultWorkerConfig, "worker.yaml")
	from := fset.String("from", "", "<src-worker>/<src-project>")
	only := fset.String("only", "", "comma-separated keys to copy (default: the whole file)")
	force := fset.Bool("force", false, "replace an existing .env")
	merge := fset.Bool("merge", false, "update only the received keys in an existing .env")
	pos, err := parseInterspersed(fset, args)
	if err != nil || len(pos) != 1 {
		return errors.New(secretsUsage)
	}
	dst := pos[0]
	srcWorker, srcProject, ok := strings.Cut(*from, "/")
	if !ok || srcWorker == "" || srcProject == "" {
		return errors.New("--from must be <src-worker>/<src-project>")
	}
	if *force && *merge {
		return errors.New("--force and --merge are mutually exclusive")
	}
	mode := modeNew
	if *force {
		mode = modeForce
	} else if *merge {
		mode = modeMerge
	}
	keys := splitKeys(*only)
	cfg, api, err := workerAPI(*cfgPath)
	if err != nil {
		return err
	}
	path := secrets.File(cfg.DataDir, dst)
	if mode == modeNew {
		if err := mustNotExist(path); err != nil {
			return err
		}
	}
	priv, err := secrets.NewTransferKey()
	if err != nil {
		return err
	}
	pub := priv.PublicKey().Bytes()
	t, err := api.CreateSecretTransfer(ctx, protocol.SecretTransferRequest{SrcWorker: srcWorker, SrcProject: srcProject,
		DstProject: dst, Keys: keys, Pubkey: base64.StdEncoding.EncodeToString(pub)})
	if err != nil {
		return err
	}
	if t.SrcWorker != srcWorker || t.SrcProject != srcProject || t.DstProject != dst || !slices.Equal(slices.Sorted(slices.Values(t.Keys)), slices.Sorted(slices.Values(keys))) {
		cancelTransfer(api, t.ID)
		return errors.New("the server answered with a different request; cancelled")
	}
	fmt.Fprintf(sio.out, "transfer %s: %s/%s -> %s/%s (keys: %s)\nfingerprint: %s\n\non %s run:\n\n  drover secrets send %s -c <worker.yaml>\n\nand send only if it shows exactly this fingerprint. Waiting (expires %s)...\n",
		t.ID, t.SrcWorker, t.SrcProject, t.DstWorker, t.DstProject, keysLabel(keys), secrets.Fingerprint(t.ID, pub), t.SrcWorker, t.ID, localTime(t.ExpiresAt))
	rc := receiver{api: api, priv: priv, req: t, keys: keys, dataDir: cfg.DataDir, mode: mode, out: sio.out, poll: sio.poll}
	err = rc.wait(ctx)
	if err != nil && (ctx.Err() != nil || !errors.As(err, new(transferEndedError))) {
		cancelTransfer(api, t.ID)
	}
	return err
}

func mustNotExist(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists; pass --force to replace it or --merge to update only the received keys", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func cancelTransfer(api *client.Client, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	api.CancelSecretTransfer(ctx, id)
}

type transferEndedError struct{ id, status string }

func (e transferEndedError) Error() string { return "transfer " + e.id + " was " + e.status }

type receiver struct {
	api     *client.Client
	priv    *ecdh.PrivateKey
	req     protocol.SecretTransfer
	keys    []string
	dataDir string
	mode    requestMode
	out     io.Writer
	poll    time.Duration
}

func (rc receiver) wait(ctx context.Context) error {
	req, api := rc.req, rc.api
	ctx, cancel := context.WithDeadline(ctx, req.ExpiresAt.Add(expiryMargin))
	defer cancel()
	tick := time.NewTicker(rc.poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("transfer %s expired before the source sent it", req.ID)
			}
			return fmt.Errorf("transfer %s: %w", req.ID, ctx.Err())
		case <-tick.C:
		}
		t, err := api.SecretTransfer(ctx, req.ID)
		if err != nil {
			if client.IsTemporary(err) && ctx.Err() == nil {
				continue
			}
			return err
		}
		switch t.Status {
		case protocol.SecretTransferPending:
			continue
		case protocol.SecretTransferSent:
			return rc.deliver(ctx, t.Ciphertext)
		default:
			return transferEndedError{req.ID, t.Status}
		}
	}
}

func (rc receiver) deliver(ctx context.Context, ciphertext string) error {
	api, req, keys := rc.api, rc.req, rc.keys
	path := secrets.File(rc.dataDir, req.DstProject)
	fail := func(err error) error {
		api.AckSecretTransfer(ctx, req.ID, false)
		return fmt.Errorf("%w (transfer %s rejected)", err, req.ID)
	}
	meta := transferMeta(req)
	meta.Keys = keys
	env, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return fail(secrets.ErrDecrypt)
	}
	data, err := secrets.Open(rc.priv, meta, env)
	if err != nil {
		return fail(secrets.ErrDecrypt)
	}
	received := secrets.Keys(secrets.Parse(data))
	if len(keys) > 0 && slices.ContainsFunc(received, func(k string) bool { return !slices.Contains(keys, k) }) {
		return fail(secrets.ErrDecrypt)
	}
	switch rc.mode {
	case modeNew:
		if err := mustNotExist(path); err != nil {
			return fail(err)
		}
	case modeMerge:
		existing, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
		if err == nil {
			data = secrets.Merge(existing, data)
		}
	}
	if err := secrets.WriteFile(rc.dataDir, req.DstProject, data); err != nil {
		return fail(err)
	}
	if err := api.AckSecretTransfer(ctx, req.ID, true); err != nil {
		return fmt.Errorf("wrote %s but could not confirm the delivery: %w", path, err)
	}
	fmt.Fprintf(rc.out, "wrote %s (%d keys received, mode 0600)\na running worker loads it on its next project reload or restart\n", path, len(received))
	return nil
}

func secretsPending(ctx context.Context, args []string, sio secretsIO) error {
	fset := flag.NewFlagSet("secrets pending", flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	cfgPath := fset.String("c", defaultWorkerConfig, "worker.yaml")
	pos, err := parseInterspersed(fset, args)
	if err != nil || len(pos) != 0 {
		return errors.New(secretsUsage)
	}
	_, api, err := workerAPI(*cfgPath)
	if err != nil {
		return err
	}
	ts, err := api.PendingSecretTransfers(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(sio.out, 0, 2, 2, ' ', 0)
	defer tw.Flush()
	fmt.Fprintln(tw, "ID\tTO\tFROM PROJECT\tKEYS\tEXPIRES")
	for _, t := range ts {
		fmt.Fprintf(tw, "%s\t%s/%s\t%s\t%s\t%s\n", t.ID, t.DstWorker, t.DstProject, t.SrcProject, keysLabel(t.Keys), localTime(t.ExpiresAt))
	}
	return nil
}

func secretsSend(ctx context.Context, args []string, sio secretsIO) error {
	fset := flag.NewFlagSet("secrets send", flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	cfgPath := fset.String("c", defaultWorkerConfig, "worker.yaml")
	yes := fset.Bool("yes", false, "send without asking (only after comparing the fingerprint)")
	pos, err := parseInterspersed(fset, args)
	if err != nil || len(pos) != 1 {
		return errors.New(secretsUsage)
	}
	cfg, api, err := workerAPI(*cfgPath)
	if err != nil {
		return err
	}
	t, err := api.SecretTransfer(ctx, pos[0])
	if err != nil {
		return err
	}
	if t.Status != protocol.SecretTransferPending {
		return fmt.Errorf("transfer %s is %s", t.ID, t.Status)
	}
	pub, err := base64.StdEncoding.DecodeString(t.Pubkey)
	if err != nil || len(pub) != 32 {
		return fmt.Errorf("transfer %s has an invalid public key", t.ID)
	}
	fmt.Fprintf(sio.out, "transfer %s\n  from: %s/%s\n  to:   %s/%s\n  keys: %s\n  fingerprint: %s\nSend only if this fingerprint is exactly the one shown by drover secrets request on %s.\n",
		t.ID, t.SrcWorker, t.SrcProject, t.DstWorker, t.DstProject, keysLabel(t.Keys), secrets.Fingerprint(t.ID, pub), t.DstWorker)
	if !*yes {
		if !sio.tty {
			return errors.New("no terminal to confirm on; compare the fingerprint and pass --yes")
		}
		fmt.Fprint(sio.out, "Send? [y/N] ")
		line, _ := bufio.NewReader(sio.in).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			if err := api.RejectSecretTransfer(ctx, t.ID); err != nil {
				return err
			}
			fmt.Fprintf(sio.out, "rejected transfer %s\n", t.ID)
			return nil
		}
	}
	src := secrets.File(cfg.DataDir, t.SrcProject)
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(f, secretsMaxPayload+1))
	st, serr := f.Stat()
	f.Close()
	if err != nil {
		return err
	}
	if serr == nil && st.Mode().Perm()&0o077 != 0 {
		fmt.Fprintf(sio.out, "warning: %s is readable by group/others (chmod 600)\n", src)
	}
	if len(t.Keys) > 0 {
		var missing []string
		data, missing = secrets.Filter(secrets.Parse(data), t.Keys)
		if len(missing) > 0 {
			return fmt.Errorf("missing keys in %s.env: %s", t.SrcProject, strings.Join(missing, ", "))
		}
	}
	if len(data) > secretsMaxPayload-1-32-12-16 {
		return fmt.Errorf("%s is too large to transfer (max %d KiB)", src, secretsMaxPayload>>10)
	}
	env, err := secrets.Seal(pub, transferMeta(t), data)
	if err != nil {
		return err
	}
	if err := api.SendSecretTransfer(ctx, t.ID, base64.StdEncoding.EncodeToString(env)); err != nil {
		return err
	}
	fmt.Fprintf(sio.out, "sent transfer %s; %s decrypts it and writes %s.env\n", t.ID, t.DstWorker, t.DstProject)
	return nil
}

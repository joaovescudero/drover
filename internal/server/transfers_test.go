package server

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"database/sql"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/store"

	_ "modernc.org/sqlite"
)

const (
	stSecretValue = "sup3r-s3cret-v4lue"
	stOnlyKey     = "ONLY_THIS_KEY_NAME"
)

type bodyRecorder struct {
	mu     sync.Mutex
	bodies []string
	next   http.RoundTripper
}

func (b *bodyRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		b.mu.Lock()
		b.bodies = append(b.bodies, r.URL.String()+" "+string(data))
		b.mu.Unlock()
	}
	return b.next.RoundTrip(r)
}

type transferEnv struct {
	*pairEnv
	rec *bodyRecorder
}

func newTransferEnv(t *testing.T) *transferEnv {
	t.Helper()
	root := t.TempDir()
	writePairProject(t, root, "acme", "hosts: [w1, w2]\n")
	writePairProject(t, root, "beta", "hosts: [w2]\n")
	writePairProject(t, root, "solo", "hosts: [w1]\n")
	writePairProject(t, root, "open", "")
	t.Setenv("T_ST_ADMIN", strings.Repeat("a", 20))
	workers := map[string]string{}
	for _, w := range []string{"w1", "w2", "w3"} {
		env := "T_ST_" + strings.ToUpper(w)
		t.Setenv(env, strings.Repeat(w[1:], 20))
		workers[w] = "osenv:" + env
	}
	e := &pairEnv{root: root, logs: &syncBuffer{}, cfg: &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ST_ADMIN", Workers: workers}}
	s, err := New(e.cfg, slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	e.s, e.ts = s, httptest.NewServer(s.routes())
	e.admin = client.New(e.ts.URL, strings.Repeat("a", 20))
	t.Cleanup(e.stop)
	te := &transferEnv{pairEnv: e, rec: &bodyRecorder{next: http.DefaultTransport}}
	te.admin.HTTP = &http.Client{Transport: te.rec}
	return te
}

func (e *transferEnv) worker(id string) *client.Client {
	c := client.New(e.ts.URL, strings.Repeat(id[1:], 20))
	c.HTTP = &http.Client{Transport: e.rec}
	return c
}

func (e *transferEnv) request(t *testing.T, dst, srcWorker, srcProject, dstProject string, keys ...string) (protocol.SecretTransfer, *ecdh.PrivateKey) {
	t.Helper()
	priv, err := secrets.NewTransferKey()
	if err != nil {
		t.Fatal(err)
	}
	tr, err := e.worker(dst).CreateSecretTransfer(context.Background(), protocol.SecretTransferRequest{SrcWorker: srcWorker, SrcProject: srcProject,
		DstProject: dstProject, Keys: append([]string{}, keys...), Pubkey: base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())})
	if err != nil {
		t.Fatalf("create transfer: %v", err)
	}
	return tr, priv
}

func meta(t protocol.SecretTransfer) secrets.TransferMeta {
	return secrets.TransferMeta{ID: t.ID, SrcWorker: t.SrcWorker, SrcProject: t.SrcProject, DstWorker: t.DstWorker, DstProject: t.DstProject, Keys: t.Keys}
}

func (e *transferEnv) send(t *testing.T, src string, id string, plaintext []byte) protocol.SecretTransfer {
	t.Helper()
	ctx := context.Background()
	tr, err := e.worker(src).SecretTransfer(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := base64.StdEncoding.DecodeString(tr.Pubkey)
	env, err := secrets.Seal(pub, meta(tr), plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.worker(src).SendSecretTransfer(ctx, id, base64.StdEncoding.EncodeToString(env)); err != nil {
		t.Fatal(err)
	}
	return tr
}

func (e *transferEnv) receive(t *testing.T, dst string, id string, priv *ecdh.PrivateKey, keys []string) ([]byte, error) {
	t.Helper()
	ctx := context.Background()
	tr, err := e.worker(dst).SecretTransfer(ctx, id)
	if err != nil || tr.Status != protocol.SecretTransferSent || tr.Ciphertext == "" {
		t.Fatalf("receive: %+v %v", tr, err)
	}
	env, _ := base64.StdEncoding.DecodeString(tr.Ciphertext)
	m := meta(tr)
	m.Keys = keys
	pt, err := secrets.Open(priv, m, env)
	if ackErr := e.worker(dst).AckSecretTransfer(ctx, id, err == nil); ackErr != nil {
		t.Fatal(ackErr)
	}
	return pt, err
}

func (e *transferEnv) dump(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{`SELECT id, src_worker, src_project, dst_worker, dst_project, keys_filter, pubkey, COALESCE(ciphertext,''), status FROM secret_transfers`,
		`SELECT kind || ' ' || ref_id, '', '', '', '', '', '', '', '' FROM changes`} {
		rows, err := e.db(t).Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			v := make([]string, 9)
			ptrs := make([]any, len(v))
			for i := range v {
				ptrs[i] = &v[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			b.WriteString(strings.Join(v, "|") + "\n")
		}
		rows.Close()
	}
	return b.String()
}

func (e *transferEnv) db(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.cfg.DataDir, "drover.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func (e *transferEnv) ciphertextNull(t *testing.T, id string) bool {
	t.Helper()
	var n int
	if err := e.db(t).QueryRow(`SELECT COUNT(*) FROM secret_transfers WHERE id=? AND ciphertext IS NULL`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func (e *transferEnv) streamPayloads(t *testing.T) string {
	t.Helper()
	chs, err := e.s.store.Changes(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := e.s.changeMessages(chs)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, m := range msgs {
		if m.kind == protocol.StreamSecretTransfer {
			b.Write(m.data)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func wantCode(t *testing.T, err error, code int, what string) {
	t.Helper()
	if statusCode(err) != code {
		t.Fatalf("%s: got %v, want %d", what, err, code)
	}
}

func TestSecretTransferE2E(t *testing.T) {
	e := newTransferEnv(t)
	ctx := context.Background()
	plaintext := []byte("# acme\r\nGITHUB_TOKEN=" + stSecretValue + "\r\n" + stOnlyKey + "=other-" + stSecretValue + "\r\nCMD=!echo hi\r\n")

	tr, priv := e.request(t, "w2", "w1", "acme", "acme")
	if tr.Status != protocol.SecretTransferPending || tr.DstWorker != "w2" || tr.Keys == nil || tr.Ciphertext != "" {
		t.Fatalf("created %+v", tr)
	}
	if got := tr.ExpiresAt.Sub(tr.CreatedAt); got != transferTTL {
		t.Fatalf("ttl %s", got)
	}
	dstFP := secrets.Fingerprint(tr.ID, priv.PublicKey().Bytes())
	pend, err := e.worker("w1").PendingSecretTransfers(ctx)
	if err != nil || len(pend) != 1 || pend[0].ID != tr.ID || pend[0].Ciphertext != "" {
		t.Fatalf("pending %+v %v", pend, err)
	}
	if p, _ := e.worker("w2").PendingSecretTransfers(ctx); len(p) != 0 {
		t.Fatalf("dst sees its own request as pending: %+v", p)
	}
	srcView := e.send(t, "w1", tr.ID, plaintext)
	srcPub, _ := base64.StdEncoding.DecodeString(srcView.Pubkey)
	if secrets.Fingerprint(srcView.ID, srcPub) != dstFP {
		t.Fatal("fingerprints differ")
	}
	if v, _ := e.worker("w1").SecretTransfer(ctx, tr.ID); v.Ciphertext != "" || v.Status != protocol.SecretTransferSent {
		t.Fatalf("src sees %+v", v)
	}
	pt, err := e.receive(t, "w2", tr.ID, priv, nil)
	if err != nil || !bytes.Equal(pt, plaintext) {
		t.Fatalf("plaintext %q %v", pt, err)
	}
	if v, _ := e.worker("w2").SecretTransfer(ctx, tr.ID); v.Status != protocol.SecretTransferDelivered || v.Ciphertext != "" || !e.ciphertextNull(t, tr.ID) {
		t.Fatalf("delivered %+v", v)
	}

	same, spriv := e.request(t, "w1", "w1", "acme", "solo", stOnlyKey)
	filtered, missing := secrets.Filter(secrets.Parse(plaintext), same.Keys)
	if missing != nil {
		t.Fatal(missing)
	}
	e.send(t, "w1", same.ID, filtered)
	if pt, err := e.receive(t, "w1", same.ID, spriv, []string{stOnlyKey}); err != nil || string(pt) != stOnlyKey+"=other-"+stSecretValue+"\r\n" {
		t.Fatalf("same worker: %q %v", pt, err)
	}

	list, err := e.admin.SecretTransfers(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("admin list %+v %v", list, err)
	}
	for _, x := range list {
		if x.Pubkey != "" || x.Ciphertext != "" || x.Status != protocol.SecretTransferDelivered {
			t.Fatalf("admin list exposes %+v", x)
		}
	}
	feed := e.streamPayloads(t)
	if !strings.Contains(feed, tr.ID) || strings.Contains(feed, "pubkey") || strings.Contains(feed, "ciphertext") {
		t.Fatalf("change feed: %s", feed)
	}

	everything := strings.Join(e.rec.bodies, "\n") + e.dump(t) + feed
	for _, leak := range []string{stSecretValue, "GITHUB_TOKEN", "echo hi"} {
		if strings.Contains(everything, leak) {
			t.Fatalf("server saw %q:\n%s", leak, everything)
		}
	}
	for _, leak := range []string{stSecretValue, stOnlyKey, tr.Pubkey, same.Pubkey} {
		if strings.Contains(e.logs.String(), leak) {
			t.Fatalf("logs contain %q:\n%s", leak, e.logs.String())
		}
	}
	if !strings.Contains(e.logs.String(), "transfer="+tr.ID) {
		t.Fatalf("logs miss the transfer:\n%s", e.logs.String())
	}
}

func TestSecretTransferAuthorization(t *testing.T) {
	e := newTransferEnv(t)
	ctx := context.Background()
	pub := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	create := func(dst string, req protocol.SecretTransferRequest) error {
		req.Pubkey = pub
		_, err := e.worker(dst).CreateSecretTransfer(ctx, req)
		return err
	}
	for name, c := range map[string]struct {
		dst  string
		req  protocol.SecretTransferRequest
		code int
	}{
		"dst not assigned":     {"w3", protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "acme", DstProject: "acme"}, 403},
		"src not assigned":     {"w2", protocol.SecretTransferRequest{SrcWorker: "w3", SrcProject: "acme", DstProject: "acme"}, 403},
		"unknown src":          {"w2", protocol.SecretTransferRequest{SrcWorker: "ghost", SrcProject: "open", DstProject: "acme"}, 403},
		"unknown dst project":  {"w2", protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "acme", DstProject: "nope"}, 403},
		"same worker, project": {"w1", protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "solo", DstProject: "solo"}, 400},
		"invalid key":          {"w2", protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "acme", DstProject: "acme", Keys: []string{"1A"}}, 400},
		"duplicate key":        {"w2", protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "acme", DstProject: "acme", Keys: []string{"A", "A"}}, 400},
	} {
		wantCode(t, create(c.dst, c.req), c.code, name)
	}
	for _, bad := range []string{"", "!!", base64.StdEncoding.EncodeToString(make([]byte, 31)), base64.StdEncoding.EncodeToString(make([]byte, 33))} {
		_, err := e.worker("w2").CreateSecretTransfer(ctx, protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "acme", DstProject: "acme", Pubkey: bad})
		wantCode(t, err, 400, "pubkey "+bad)
	}
	if err := create("w3", protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "open", DstProject: "open"}); err != nil {
		t.Fatalf("project without hosts: %v", err)
	}

	e.s.paired.add(hashHex("paired-token"), "pw")
	if err := create("w2", protocol.SecretTransferRequest{SrcWorker: "pw", SrcProject: "open", DstProject: "acme"}); err != nil {
		t.Fatalf("paired src: %v", err)
	}
	e.s.paired.revoke("pw")
	wantCode(t, create("w2", protocol.SecretTransferRequest{SrcWorker: "pw", SrcProject: "open", DstProject: "acme"}), 403, "revoked src")

	tr, _ := e.request(t, "w2", "w1", "acme", "acme")
	ct := base64.StdEncoding.EncodeToString([]byte("opaque"))
	w3 := e.worker("w3")
	_, err := w3.SecretTransfer(ctx, tr.ID)
	wantCode(t, err, 403, "third GET")
	wantCode(t, w3.SendSecretTransfer(ctx, tr.ID, ct), 403, "third payload")
	wantCode(t, w3.RejectSecretTransfer(ctx, tr.ID), 403, "third reject")
	wantCode(t, w3.AckSecretTransfer(ctx, tr.ID, true), 403, "third ack")
	wantCode(t, w3.CancelSecretTransfer(ctx, tr.ID), 403, "third delete")
	_, err = e.worker("w2").SecretTransfer(ctx, "does-not-exist")
	wantCode(t, err, 403, "unknown id")
	wantCode(t, e.worker("w2").SendSecretTransfer(ctx, tr.ID, ct), 403, "dst payload")
	wantCode(t, e.worker("w2").RejectSecretTransfer(ctx, tr.ID), 403, "dst reject")
	wantCode(t, e.worker("w1").AckSecretTransfer(ctx, tr.ID, true), 403, "src ack")
	wantCode(t, e.worker("w1").CancelSecretTransfer(ctx, tr.ID), 403, "src delete")

	ps, err := e.s.store.ProjectSettings("acme")
	if err != nil {
		t.Fatal(err)
	}
	hosts := []string{"w2"}
	ps.Hosts = &hosts
	if _, _, err := e.s.applyProjectSettings("acme", ps); err != nil {
		t.Fatal(err)
	}
	_, err = e.worker("w1").SecretTransfer(ctx, tr.ID)
	wantCode(t, err, 403, "src unassigned GET")
	wantCode(t, e.worker("w1").SendSecretTransfer(ctx, tr.ID, ct), 403, "src unassigned payload")
	p, _ := e.worker("w1").PendingSecretTransfers(ctx)
	for _, x := range p {
		if x.ID == tr.ID {
			t.Fatalf("unassigned src still lists %+v", x)
		}
	}
}

func TestSecretTransferLimitsAndStates(t *testing.T) {
	e := newTransferEnv(t)
	ctx := context.Background()
	tr, _ := e.request(t, "w2", "w1", "acme", "acme")
	big := base64.StdEncoding.EncodeToString(make([]byte, transferMaxPayload+1))
	wantCode(t, e.worker("w1").SendSecretTransfer(ctx, tr.ID, big), 413, "payload too large")
	huge := base64.StdEncoding.EncodeToString(make([]byte, 2*transferMaxPayload))
	wantCode(t, e.worker("w1").SendSecretTransfer(ctx, tr.ID, huge), 413, "body too large")
	ok := base64.StdEncoding.EncodeToString([]byte("opaque"))
	if err := e.worker("w1").SendSecretTransfer(ctx, tr.ID, ok); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.worker("w1").SendSecretTransfer(ctx, tr.ID, ok), 409, "second payload")
	wantCode(t, e.worker("w1").RejectSecretTransfer(ctx, tr.ID), 409, "reject after send")
	if err := e.worker("w2").CancelSecretTransfer(ctx, tr.ID); err != nil {
		t.Fatal(err)
	}
	if !e.ciphertextNull(t, tr.ID) {
		t.Fatal("ciphertext kept after cancel")
	}

	rej, _ := e.request(t, "w2", "w1", "acme", "acme")
	if err := e.worker("w1").RejectSecretTransfer(ctx, rej.ID); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.worker("w2").SecretTransfer(ctx, rej.ID); v.Status != protocol.SecretTransferRejected {
		t.Fatalf("reject: %+v", v)
	}

	tam, tpriv := e.request(t, "w2", "w1", "acme", "acme")
	view, _ := e.worker("w1").SecretTransfer(ctx, tam.ID)
	pub, _ := base64.StdEncoding.DecodeString(view.Pubkey)
	env, _ := secrets.Seal(pub, meta(view), []byte("A="+stSecretValue+"\n"))
	env[len(env)-1] ^= 1
	if err := e.worker("w1").SendSecretTransfer(ctx, tam.ID, base64.StdEncoding.EncodeToString(env)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.receive(t, "w2", tam.ID, tpriv, nil); err == nil || err.Error() != secrets.ErrDecrypt.Error() {
		t.Fatalf("tampered payload: %v", err)
	}
	if v, _ := e.worker("w2").SecretTransfer(ctx, tam.ID); v.Status != protocol.SecretTransferRejected || !e.ciphertextNull(t, tam.ID) {
		t.Fatalf("tampered: %+v", v)
	}

	adm, _ := e.request(t, "w2", "w1", "acme", "acme")
	wantCode(t, e.admin.AdminCancelSecretTransfer(ctx, "nope"), 404, "admin cancel unknown")
	if err := e.admin.AdminCancelSecretTransfer(ctx, adm.ID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.admin.AdminCancelSecretTransfer(ctx, adm.ID), 409, "admin cancel twice")
	if v, _ := e.worker("w2").SecretTransfer(ctx, adm.ID); v.Status != protocol.SecretTransferCancelled {
		t.Fatalf("admin cancel: %+v", v)
	}

	for i := range transferMaxPending {
		if _, err := e.worker("w2").CreateSecretTransfer(ctx, protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "acme", DstProject: "acme",
			Pubkey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{byte(i + 1)}, 32))}); err != nil {
			t.Fatalf("pending %d: %v", i, err)
		}
	}
	_, err := e.worker("w2").CreateSecretTransfer(ctx, protocol.SecretTransferRequest{SrcWorker: "w1", SrcProject: "acme", DstProject: "acme",
		Pubkey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{99}, 32))})
	wantCode(t, err, 429, "too many pending")
	if _, err := e.worker("w1").CreateSecretTransfer(ctx, protocol.SecretTransferRequest{SrcWorker: "w2", SrcProject: "acme", DstProject: "acme",
		Pubkey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{99}, 32))}); err != nil {
		t.Fatalf("the limit is per destination: %v", err)
	}
}

func TestSecretTransferGC(t *testing.T) {
	e := newTransferEnv(t)
	ctx := context.Background()
	tr, _ := e.request(t, "w2", "w1", "acme", "acme")
	if err := e.worker("w1").SendSecretTransfer(ctx, tr.ID, base64.StdEncoding.EncodeToString([]byte("opaque"))); err != nil {
		t.Fatal(err)
	}
	pend, _ := e.request(t, "w2", "w1", "acme", "acme")
	advanceClock(e.s, transferTTL+time.Second)
	e.s.gcSecretTransfers(e.s.opts.now())
	for _, id := range []string{tr.ID, pend.ID} {
		got, err := e.s.store.SecretTransfer(id)
		if err != nil || got.Status != protocol.SecretTransferExpired || !e.ciphertextNull(t, id) {
			t.Fatalf("after gc %+v %v", got, err)
		}
	}
	wantCode(t, e.worker("w2").AckSecretTransfer(ctx, tr.ID, true), 409, "ack after expiry")
	advanceClock(e.s, transferRetention+time.Minute)
	e.s.gcSecretTransfers(e.s.opts.now())
	if _, err := e.s.store.SecretTransfer(tr.ID); err != store.ErrNotFound {
		t.Fatalf("not pruned: %v", err)
	}
	if !strings.Contains(e.logs.String(), "secret transfers expired") {
		t.Fatalf("gc log missing:\n%s", e.logs.String())
	}
}

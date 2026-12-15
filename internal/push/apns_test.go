package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

// writeKey writes a fresh P-256 key as a PKCS#8 PEM (.p8) and returns it.
func writeKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "AuthKey_KEY1234567.p8")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return k, path
}

type seen struct {
	proto  int
	host   string
	path   string
	header http.Header
	body   []byte
}

// fakeAPNs is an HTTP/2 TLS server answering with reply (200 by default).
type fakeAPNs struct {
	*httptest.Server
	mu    sync.Mutex
	reqs  []seen
	reply func(n int, r *http.Request, w http.ResponseWriter) // n: 0-based request index
}

func newFake(t *testing.T) *fakeAPNs {
	f := &fakeAPNs{}
	f.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		n := len(f.reqs)
		f.reqs = append(f.reqs, seen{proto: r.ProtoMajor, host: r.Host, path: r.URL.Path, header: r.Header.Clone(), body: b})
		reply := f.reply
		f.mu.Unlock()
		w.Header().Set("apns-id", "id-"+strconv.Itoa(n))
		if reply != nil {
			reply(n, r, w)
		}
	}))
	f.EnableHTTP2 = true
	f.StartTLS()
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPNs) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.reqs...)
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestAPNs(t *testing.T, f *fakeAPNs) (*APNs, *ecdsa.PrivateKey, *clock) {
	t.Helper()
	_, path := writeKey(t)
	k, err := LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewAPNs(Config{TeamID: "TEAM123456", KeyID: "KEY1234567", BundleID: "com.example.app", Key: k})
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	a.Client, a.Now = f.Client(), c.now
	a.ProductionURL, a.SandboxURL = f.URL+"/prod", f.URL+"/sandbox"
	return a, k, c
}

func note(env string) Notification {
	return Notification{Token: "abcdef0123", Environment: env, CollapseID: "run-1",
		Expiration: time.Unix(1_700_086_400, 0), Payload: []byte(`{"aps":{}}`)}
}

func bearer(t *testing.T, h http.Header) string {
	t.Helper()
	v := h.Get("authorization")
	if !strings.HasPrefix(v, "bearer ") {
		t.Fatalf("authorization = %q", v)
	}
	return strings.TrimPrefix(v, "bearer ")
}

func TestLoadKey(t *testing.T) {
	_, good := writeKey(t)
	if _, err := LoadKey(good); err != nil {
		t.Fatalf("good key: %v", err)
	}
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.p8")
	os.WriteFile(bad, []byte("not a key"), 0o600)
	if _, err := LoadKey(bad); err == nil || !strings.Contains(err.Error(), "not a PEM ECDSA private key") {
		t.Fatalf("bad key: %v", err)
	}
	k384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(k384)
	p384 := filepath.Join(dir, "p384.p8")
	os.WriteFile(p384, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	if _, err := LoadKey(p384); err == nil || !strings.Contains(err.Error(), "P-256") {
		t.Fatalf("P-384 key: %v", err)
	}
	if _, err := LoadKey(filepath.Join(dir, "missing.p8")); err == nil {
		t.Fatal("missing key accepted")
	}
}

func TestNewAPNsValidation(t *testing.T) {
	k, _ := writeKey(t)
	full := Config{TeamID: "T", KeyID: "K", BundleID: "b", Key: k}
	for name, mod := range map[string]func(*Config){
		"team_id":   func(c *Config) { c.TeamID = "" },
		"key_id":    func(c *Config) { c.KeyID = "" },
		"bundle_id": func(c *Config) { c.BundleID = "" },
		"key":       func(c *Config) { c.Key = nil },
	} {
		c := full
		mod(&c)
		if _, err := NewAPNs(c); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSendRequest(t *testing.T) {
	f := newFake(t)
	a, k, c := newTestAPNs(t, f)
	res, err := a.Send(context.Background(), note(EnvProduction))
	if err != nil || res.Status != 200 || res.APNsID != "id-0" {
		t.Fatalf("send: %+v %v", res, err)
	}
	r := f.requests()[0]
	if r.proto != 2 {
		t.Errorf("proto = HTTP/%d, want 2", r.proto)
	}
	if r.path != "/prod/3/device/abcdef0123" {
		t.Errorf("path = %s", r.path)
	}
	want := map[string]string{
		"apns-topic": "com.example.app", "apns-push-type": "alert", "apns-priority": "10",
		"apns-expiration": "1700086400", "apns-collapse-id": "run-1", "content-type": "application/json",
	}
	for h, v := range want {
		if got := r.header.Get(h); got != v {
			t.Errorf("%s = %q, want %q", h, got, v)
		}
	}
	if string(r.body) != `{"aps":{}}` {
		t.Errorf("body = %s", r.body)
	}
	tok, err := jwt.Parse(bearer(t, r.header), func(*jwt.Token) (any, error) { return &k.PublicKey, nil },
		jwt.WithValidMethods([]string{"ES256"}), jwt.WithoutClaimsValidation())
	if err != nil {
		t.Fatalf("jwt: %v", err)
	}
	if tok.Header["alg"] != "ES256" || tok.Header["kid"] != "KEY1234567" {
		t.Errorf("jwt header = %v", tok.Header)
	}
	cl := tok.Claims.(jwt.MapClaims)
	if cl["iss"] != "TEAM123456" || cl["iat"] != float64(c.t.Unix()) || cl["exp"] != nil {
		t.Errorf("jwt claims = %v", cl)
	}
}

func TestSendEnvironment(t *testing.T) {
	f := newFake(t)
	a, _, _ := newTestAPNs(t, f)
	for _, env := range []string{EnvSandbox, EnvProduction} {
		if _, err := a.Send(context.Background(), note(env)); err != nil {
			t.Fatal(err)
		}
	}
	rs := f.requests()
	if rs[0].path != "/sandbox/3/device/abcdef0123" || rs[1].path != "/prod/3/device/abcdef0123" {
		t.Fatalf("paths: %s, %s", rs[0].path, rs[1].path)
	}
	if _, err := a.Send(context.Background(), note("staging")); err == nil {
		t.Fatal("unknown environment accepted")
	}
	// Defaults are Apple's hosts.
	b, _ := NewAPNs(Config{TeamID: "T", KeyID: "K", BundleID: "b", Key: a.cfg.Key})
	if b.ProductionURL != "https://api.push.apple.com" || b.SandboxURL != "https://api.sandbox.push.apple.com" {
		t.Fatalf("default URLs: %s %s", b.ProductionURL, b.SandboxURL)
	}
}

func TestProviderTokenCache(t *testing.T) {
	f := newFake(t)
	a, _, c := newTestAPNs(t, f)
	send := func() string {
		t.Helper()
		if _, err := a.Send(context.Background(), note(EnvSandbox)); err != nil {
			t.Fatal(err)
		}
		rs := f.requests()
		return bearer(t, rs[len(rs)-1].header)
	}
	first := send()
	c.t = c.t.Add(44 * time.Minute)
	if again := send(); again != first {
		t.Fatal("token renewed before 45 min")
	}
	c.t = c.t.Add(time.Minute)
	if renewed := send(); renewed == first {
		t.Fatal("token not renewed after 45 min")
	}
}

func TestExpiredProviderTokenRetriesOnce(t *testing.T) {
	f := newFake(t)
	a, _, c := newTestAPNs(t, f)
	f.reply = func(n int, _ *http.Request, w http.ResponseWriter) {
		if n == 0 {
			c.t = c.t.Add(time.Second) // the new JWT gets another iat
			w.WriteHeader(403)
			io.WriteString(w, `{"reason":"ExpiredProviderToken"}`)
		}
	}
	res, err := a.Send(context.Background(), note(EnvSandbox))
	if err != nil || res.Status != 200 {
		t.Fatalf("send: %+v %v", res, err)
	}
	rs := f.requests()
	if len(rs) != 2 || bearer(t, rs[0].header) == bearer(t, rs[1].header) {
		t.Fatalf("want 2 requests with different JWTs, got %d", len(rs))
	}

	// Still expired after renewing: no loop, the 403 comes back.
	f.reply = func(_ int, _ *http.Request, w http.ResponseWriter) {
		c.t = c.t.Add(time.Second)
		w.WriteHeader(403)
		io.WriteString(w, `{"reason":"ExpiredProviderToken"}`)
	}
	res, err = a.Send(context.Background(), note(EnvSandbox))
	if err != nil || res.Status != 403 || res.Reason != ReasonExpiredProviderToken || len(f.requests()) != 4 {
		t.Fatalf("send: %+v %v (%d requests)", res, err, len(f.requests()))
	}
}

func TestInvalidProviderTokenNoRetry(t *testing.T) {
	f := newFake(t)
	a, _, _ := newTestAPNs(t, f)
	f.reply = func(_ int, _ *http.Request, w http.ResponseWriter) {
		w.WriteHeader(403)
		io.WriteString(w, `{"reason":"InvalidProviderToken"}`)
	}
	res, err := a.Send(context.Background(), note(EnvSandbox))
	if err != nil || res.Status != 403 || res.Reason != ReasonInvalidProviderToken || len(f.requests()) != 1 {
		t.Fatalf("send: %+v %v (%d requests)", res, err, len(f.requests()))
	}
}

func TestSendResultParsing(t *testing.T) {
	f := newFake(t)
	a, _, _ := newTestAPNs(t, f)
	f.reply = func(n int, _ *http.Request, w http.ResponseWriter) {
		switch n {
		case 0:
			w.WriteHeader(410)
			io.WriteString(w, `{"reason":"Unregistered","timestamp":1700000123456}`)
		case 1:
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(429)
			io.WriteString(w, `{"reason":"TooManyRequests"}`)
		}
	}
	res, err := a.Send(context.Background(), note(EnvSandbox))
	if err != nil || res.Status != 410 || res.Reason != ReasonUnregistered || !res.Timestamp.Equal(time.UnixMilli(1700000123456)) {
		t.Fatalf("410: %+v %v", res, err)
	}
	res, err = a.Send(context.Background(), note(EnvSandbox))
	if err != nil || res.Status != 429 || res.RetryAfter != 7*time.Second {
		t.Fatalf("429: %+v %v", res, err)
	}
}

func TestSendNetworkErrorHidesToken(t *testing.T) {
	f := newFake(t)
	a, _, _ := newTestAPNs(t, f)
	f.Close()
	_, err := a.Send(context.Background(), note(EnvSandbox))
	if err == nil || strings.Contains(err.Error(), "abcdef0123") {
		t.Fatalf("err = %v", err)
	}
}

func TestPayload(t *testing.T) {
	b, err := Payload(Message{Event: EventApproval, RunID: "r1", ApprovalKey: "gate#1", Title: "acme · A-1", Body: "Waiting for approval in gate"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"aps":{"alert":{"title":"acme · A-1","body":"Waiting for approval in gate"},"sound":"default","category":"APPROVAL"},"run_id":"r1","approval_key":"gate#1","event":"approval"}`
	if string(b) != want {
		t.Fatalf("payload:\n%s\nwant\n%s", b, want)
	}
	b, _ = Payload(Message{Event: EventFailed, RunID: "r1", ApprovalKey: "ignored", Title: "t", Body: "x"})
	var p map[string]any
	json.Unmarshal(b, &p)
	if p["approval_key"] != nil || p["aps"].(map[string]any)["category"] != "RUN_STATUS" || p["event"] != "failed" {
		t.Fatalf("failed payload: %s", b)
	}
	// An ask has its own category (no decision buttons) but keeps the key.
	b, _ = Payload(Message{Event: EventInput, RunID: "r1", ApprovalKey: "ask#1", Title: "t", Body: "x"})
	p = nil
	json.Unmarshal(b, &p)
	if p["approval_key"] != "ask#1" || p["aps"].(map[string]any)["category"] != "INPUT" || p["event"] != "input" {
		t.Fatalf("input payload: %s", b)
	}
}

func TestPayloadTruncated(t *testing.T) {
	for name, body := range map[string]string{
		"ascii":   strings.Repeat("x", 10_000),
		"runes":   strings.Repeat("ação 🚀 ", 2_000),
		"escaped": strings.Repeat("<\"\n>", 3_000),
	} {
		b, err := Payload(Message{Event: EventFailed, RunID: "r1", Title: "acme · A-1", Body: "Failed in build: " + body})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(b) > MaxPayload {
			t.Fatalf("%s: %d bytes", name, len(b))
		}
		var p struct {
			APS struct {
				Alert struct{ Title, Body string }
			}
		}
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatalf("%s: invalid json: %v", name, err)
		}
		if !utf8.ValidString(p.APS.Alert.Body) || !strings.HasPrefix(p.APS.Alert.Body, "Failed in build: ") ||
			!strings.HasSuffix(p.APS.Alert.Body, "…") || p.APS.Alert.Title != "acme · A-1" {
			t.Fatalf("%s: alert %q / %.40q", name, p.APS.Alert.Title, p.APS.Alert.Body)
		}
		if len(b) < MaxPayload-16 {
			t.Errorf("%s: cut too much (%d bytes)", name, len(b))
		}
	}
	// A huge title is cut once the body is gone.
	b, err := Payload(Message{Event: EventSucceeded, RunID: "r1", Title: strings.Repeat("t", 5000), Body: "ok"})
	if err != nil || len(b) > MaxPayload || !json.Valid(b) {
		t.Fatalf("title: %d %v", len(b), err)
	}
}

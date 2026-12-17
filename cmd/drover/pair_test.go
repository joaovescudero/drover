package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/worker"
)

func fakePairServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req protocol.PairRedeemRequest
		json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/api/pair" || r.Header.Get("Authorization") != "" || req.Code != "ABCD-EFGH" || req.OS == "" {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid or expired pairing code"}`))
			return
		}
		json.NewEncoder(w).Encode(protocol.PairRedeemResponse{WorkerID: "new-host", Token: strings.Repeat("f", 48), Projects: []string{"acme"}})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func TestPairWritesConfig(t *testing.T) {
	var calls atomic.Int32
	ts := fakePairServer(t, &calls)
	dir := filepath.Join(t.TempDir(), "fresh")
	cfgPath := filepath.Join(dir, "worker.yaml")
	var out bytes.Buffer
	if err := pairCmd(context.Background(), []string{ts.URL + "/", "ABCD-EFGH", "-c", cfgPath}, &out); err != nil {
		t.Fatal(err)
	}
	tokPath := filepath.Join(dir, "worker.token")
	if mode(t, dir) != 0o700 || mode(t, cfgPath) != 0o600 || mode(t, tokPath) != 0o600 {
		t.Fatalf("modes dir=%o yaml=%o token=%o", mode(t, dir), mode(t, cfgPath), mode(t, tokPath))
	}
	if strings.Contains(out.String(), strings.Repeat("f", 48)) || !strings.Contains(out.String(), "drover worker -c "+cfgPath) {
		t.Fatalf("output:\n%s", out.String())
	}
	cfg, err := worker.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != ts.URL || cfg.Token != "file:"+tokPath || cfg.Name != "new-host" || strings.Join(cfg.Projects, ",") != "acme" ||
		!strings.HasSuffix(cfg.DataDir, ".drover") {
		t.Fatalf("worker.yaml %+v", cfg)
	}
	if b, _ := os.ReadFile(tokPath); strings.TrimSpace(string(b)) != strings.Repeat("f", 48) {
		t.Fatalf("token file %q", b)
	}

	before := calls.Load()
	err = pairCmd(context.Background(), []string{ts.URL, "ABCD-EFGH", "-c", cfgPath}, &out)
	if err == nil || !strings.Contains(err.Error(), "--force") || calls.Load() != before {
		t.Fatalf("existing files without --force: %v (calls %d -> %d)", err, before, calls.Load())
	}
	os.Remove(cfgPath)
	if err := pairCmd(context.Background(), []string{ts.URL, "ABCD-EFGH", "-c", cfgPath}, &out); err == nil || calls.Load() != before {
		t.Fatalf("existing token without --force: %v", err)
	}
	if err := pairCmd(context.Background(), []string{"--force", ts.URL, "ABCD-EFGH", "-c", cfgPath}, &out); err != nil {
		t.Fatalf("--force: %v", err)
	}
	if calls.Load() != before+1 {
		t.Fatalf("calls %d", calls.Load())
	}
	if _, err := worker.LoadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
}

func TestPairErrors(t *testing.T) {
	var calls atomic.Int32
	ts := fakePairServer(t, &calls)
	cfgPath := filepath.Join(t.TempDir(), "worker.yaml")
	err := pairCmd(context.Background(), []string{ts.URL, "WRONG", "-c", cfgPath}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "invalid or expired pairing code") {
		t.Fatalf("wrong code: %v", err)
	}
	if _, err := os.Stat(cfgPath); err == nil {
		t.Fatal("wrote worker.yaml after a failed pairing")
	}
	for _, args := range [][]string{{ts.URL}, {"cp:7420", "ABCD-EFGH"}} {
		if err := pairCmd(context.Background(), args, &bytes.Buffer{}); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

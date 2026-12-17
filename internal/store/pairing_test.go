package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

func notTaken(string) bool { return false }

func mustPair(t *testing.T, s *Store, hash, worker string, ttl time.Duration) protocol.PairingInfo {
	t.Helper()
	p, err := s.CreatePairing(NewPairing{CodeHash: hash, WorkerID: worker, Projects: []string{"acme"}, ExpiresAt: s.now().Add(ttl)})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRedeemPairingStates(t *testing.T) {
	s := openTest(t)
	p := mustPair(t, s, "h1", "w1", 10*time.Minute)
	if p.Status != protocol.PairingPending || p.ID == "" || strings.Join(p.Projects, ",") != "acme" {
		t.Fatalf("created %+v", p)
	}
	got, err := s.RedeemPairing("h1", PairRedeem{Hostname: "box", OS: "linux", Arch: "amd64", TokenHash: "t1"}, notTaken)
	if err != nil || got.WorkerID != "w1" || got.Status != protocol.PairingUsed || got.UsedAt == nil {
		t.Fatalf("redeem: %+v %v", got, err)
	}
	if _, err := s.RedeemPairing("h1", PairRedeem{TokenHash: "t2"}, notTaken); !errors.Is(err, ErrInvalidPairing) {
		t.Fatalf("reused code: %v", err)
	}
	toks, _ := s.PairedTokens()
	if toks["t1"] != "w1" || len(toks) != 1 {
		t.Fatalf("tokens %v", toks)
	}

	mustPair(t, s, "h2", "w2", time.Minute)
	advance(s, 2*time.Minute)
	if _, err := s.RedeemPairing("h2", PairRedeem{TokenHash: "t3"}, notTaken); !errors.Is(err, ErrInvalidPairing) {
		t.Fatalf("expired code: %v", err)
	}

	c := mustPair(t, s, "h3", "w3", time.Minute)
	if err := s.CancelPairing(c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelPairing(c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel twice: %v", err)
	}
	if _, err := s.RedeemPairing("h3", PairRedeem{TokenHash: "t4"}, notTaken); !errors.Is(err, ErrInvalidPairing) {
		t.Fatalf("cancelled code: %v", err)
	}

	mustPair(t, s, "h4", "cfg", time.Minute)
	if _, err := s.RedeemPairing("h4", PairRedeem{TokenHash: "t5"}, func(id string) bool { return id == "cfg" }); !errors.Is(err, ErrInvalidPairing) {
		t.Fatalf("taken id: %v", err)
	}
	if ps, _ := s.Pairings(); len(ps) != 1 || ps[0].WorkerID != "cfg" {
		t.Fatalf("taken id must leave the pairing pending: %+v", ps)
	}
}

func TestRedeemPairingAttempts(t *testing.T) {
	s := openTest(t)
	a := mustPair(t, s, "good", "w1", 10*time.Minute)
	mustPair(t, s, "other", "w2", 10*time.Minute)
	for i := range MaxPairingAttempts {
		if _, err := s.RedeemPairing(fmt.Sprintf("bad%d", i), PairRedeem{TokenHash: "x"}, notTaken); !errors.Is(err, ErrInvalidPairing) {
			t.Fatalf("wrong code %d: %v", i, err)
		}
	}
	if p, _ := s.Pairing(a.ID); p.Attempts != MaxPairingAttempts || p.Status != protocol.PairingExpired {
		t.Fatalf("after %d errors: %+v", MaxPairingAttempts, p)
	}
	if _, err := s.RedeemPairing("good", PairRedeem{TokenHash: "t"}, notTaken); !errors.Is(err, ErrInvalidPairing) {
		t.Fatalf("right code after too many errors: %v", err)
	}
	if ps, _ := s.Pairings(); len(ps) != 0 {
		t.Fatalf("exhausted pairings still pending: %+v", ps)
	}
	if n, err := s.ExpirePairings(); err != nil || n != 2 {
		t.Fatalf("expire exhausted: %d %v", n, err)
	}
}

func TestRedeemPairingConcurrent(t *testing.T) {
	s := openTest(t)
	mustPair(t, s, "h", "w1", 10*time.Minute)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if _, err := s.RedeemPairing("h", PairRedeem{TokenHash: fmt.Sprintf("t%d", i)}, notTaken); err == nil {
				ok.Add(1)
			} else if !errors.Is(err, ErrInvalidPairing) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d successful redeems, want 1", ok.Load())
	}
}

func TestPairingConflictsAndRevoke(t *testing.T) {
	s := openTest(t)
	mustPair(t, s, "h1", "w1", 10*time.Minute)
	if _, err := s.CreatePairing(NewPairing{CodeHash: "h2", WorkerID: "w1", ExpiresAt: s.now().Add(time.Minute)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending pairing for the same id: %v", err)
	}
	if _, err := s.CreatePairing(NewPairing{CodeHash: "h1", WorkerID: "w9", ExpiresAt: s.now().Add(time.Minute)}); !errors.Is(err, ErrCodeInUse) {
		t.Fatalf("duplicate code hash: %v", err)
	}
	if _, err := s.RedeemPairing("h1", PairRedeem{TokenHash: "t1"}, notTaken); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePairing(NewPairing{CodeHash: "h3", WorkerID: "w1", ExpiresAt: s.now().Add(time.Minute)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("active paired id: %v", err)
	}
	if err := s.RevokeWorkerToken("w1"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeWorkerToken("w1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke twice: %v", err)
	}
	if toks, _ := s.PairedTokens(); len(toks) != 0 {
		t.Fatalf("revoked token still active: %v", toks)
	}
	if ws, _ := s.PairedWorkers(); len(ws) != 1 || !ws[0].Revoked {
		t.Fatalf("paired workers: %+v", ws)
	}
	mustPair(t, s, "h4", "w1", 10*time.Minute)
	if _, err := s.RedeemPairing("h4", PairRedeem{TokenHash: "t2"}, notTaken); err != nil {
		t.Fatalf("re-pair revoked id: %v", err)
	}
	toks, _ := s.PairedTokens()
	if toks["t2"] != "w1" || len(toks) != 1 {
		t.Fatalf("re-paired tokens: %v", toks)
	}
	if ws, _ := s.PairedWorkers(); len(ws) != 1 || ws[0].Revoked {
		t.Fatalf("re-paired workers: %+v", ws)
	}
}

func TestExpireAndPrunePairings(t *testing.T) {
	s := openTest(t)
	p := mustPair(t, s, "h1", "w1", time.Minute)
	mustPair(t, s, "h2", "w2", time.Hour)
	_, max0, _ := s.ChangeBounds()
	advance(s, 2*time.Minute)
	if n, err := s.ExpirePairings(); err != nil || n != 1 {
		t.Fatalf("expire: %d %v", n, err)
	}
	if n, _ := s.ExpirePairings(); n != 0 {
		t.Fatalf("expire twice: %d", n)
	}
	chs, _ := s.Changes(max0, 0)
	if len(chs) != 1 || chs[0].Kind != ChangePairing || chs[0].RefID != p.ID {
		t.Fatalf("changes %+v", chs)
	}
	if got, _ := s.Pairing(p.ID); got.Status != protocol.PairingExpired {
		t.Fatalf("status %+v", got)
	}
	if n, _ := s.PrunePairings(24 * time.Hour); n != 0 {
		t.Fatalf("pruned too early: %d", n)
	}
	advance(s, 25*time.Hour)
	if n, err := s.PrunePairings(24 * time.Hour); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if _, err := s.Pairing(p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pruned pairing: %v", err)
	}
}

func TestPairingMigratesOldDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE worker_pairings; DROP TABLE worker_tokens;
		INSERT INTO workers (id, hostname, projects, active_runs, capacity, version, last_seen) VALUES ('w1','h','[]','[]',1,'v',1)`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if ws, err := s.Workers(); err != nil || len(ws) != 1 {
		t.Fatalf("existing rows: %v %v", ws, err)
	}
	if ps, err := s.Pairings(); err != nil || ps == nil || len(ps) != 0 {
		t.Fatalf("pairings on migrated db: %v %v", ps, err)
	}
}

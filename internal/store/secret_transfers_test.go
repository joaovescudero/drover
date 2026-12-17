package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

func newTransfer(t *testing.T, s *Store, dst string) protocol.SecretTransfer {
	t.Helper()
	tr, err := s.CreateSecretTransfer(NewSecretTransfer{SrcWorker: "w1", SrcProject: "acme", DstWorker: dst, DstProject: "acme",
		Keys: []string{"A"}, Pubkey: "PUB", ExpiresAt: s.now().Add(10 * time.Minute)}, 2)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func storedCiphertext(t *testing.T, s *Store, id string) sql.NullString {
	t.Helper()
	var ct sql.NullString
	if err := s.db.QueryRow(`SELECT ciphertext FROM secret_transfers WHERE id=?`, id).Scan(&ct); err != nil {
		t.Fatal(err)
	}
	return ct
}

func transferChanges(t *testing.T, s *Store, id string) int {
	t.Helper()
	cs, err := s.Changes(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range cs {
		if c.Kind == ChangeSecretTransfer && c.RefID == id {
			n++
		}
	}
	return n
}

func TestSecretTransferLifecycle(t *testing.T) {
	s := openTest(t)
	tr := newTransfer(t, s, "w2")
	if tr.Status != protocol.SecretTransferPending || tr.Pubkey != "PUB" || strings.Join(tr.Keys, ",") != "A" || tr.Ciphertext != "" {
		t.Fatalf("created %+v", tr)
	}
	if ps, _ := s.PendingSecretTransfersFrom("w1"); len(ps) != 1 {
		t.Fatalf("pending %+v", ps)
	}
	if ps, _ := s.PendingSecretTransfersFrom("w2"); len(ps) != 0 {
		t.Fatalf("pending for dst %+v", ps)
	}
	if err := s.FinishSecretTransfer(tr.ID, protocol.SecretTransferDelivered, protocol.SecretTransferSent); !errors.Is(err, ErrConflict) {
		t.Fatalf("ack before send: %v", err)
	}
	if err := s.SetSecretTransferPayload(tr.ID, "CT"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSecretTransferPayload(tr.ID, "CT2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second payload: %v", err)
	}
	got, _ := s.SecretTransfer(tr.ID)
	if got.Status != protocol.SecretTransferSent || got.Ciphertext != "CT" {
		t.Fatalf("sent %+v", got)
	}
	if err := s.FinishSecretTransfer(tr.ID, protocol.SecretTransferDelivered, protocol.SecretTransferSent); err != nil {
		t.Fatal(err)
	}
	if ct := storedCiphertext(t, s, tr.ID); ct.Valid {
		t.Fatal("ciphertext kept after delivered")
	}
	if err := s.FinishSecretTransfer(tr.ID, protocol.SecretTransferCancelled, protocol.SecretTransferPending, protocol.SecretTransferSent); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel delivered: %v", err)
	}
	if err := s.FinishSecretTransfer("nope", protocol.SecretTransferCancelled, protocol.SecretTransferPending); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if n := transferChanges(t, s, tr.ID); n != 3 {
		t.Fatalf("changes %d, want 3", n)
	}

	for _, final := range []string{protocol.SecretTransferRejected, protocol.SecretTransferCancelled} {
		tr := newTransfer(t, s, "w3")
		if err := s.SetSecretTransferPayload(tr.ID, "CT"); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishSecretTransfer(tr.ID, final, protocol.SecretTransferSent); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.SecretTransfer(tr.ID); got.Status != final || got.Ciphertext != "" || storedCiphertext(t, s, tr.ID).Valid {
			t.Fatalf("%s: %+v", final, got)
		}
	}
}

func TestSecretTransferLimitExpireAndPrune(t *testing.T) {
	s := openTest(t)
	a := newTransfer(t, s, "w2")
	newTransfer(t, s, "w2")
	if _, err := s.CreateSecretTransfer(NewSecretTransfer{DstWorker: "w2", ExpiresAt: s.now().Add(time.Minute)}, 2); !errors.Is(err, ErrTooManyTransfers) {
		t.Fatalf("limit: %v", err)
	}
	newTransfer(t, s, "w3")
	if err := s.SetSecretTransferPayload(a.ID, "CT"); err != nil {
		t.Fatal(err)
	}
	advance(s, 11*time.Minute)
	if got, _ := s.SecretTransfer(a.ID); got.Status != protocol.SecretTransferExpired || got.Ciphertext != "" {
		t.Fatalf("overdue reads as %+v", got)
	}
	if err := s.SetSecretTransferPayload(a.ID, "CT"); !errors.Is(err, ErrConflict) {
		t.Fatalf("payload after expiry: %v", err)
	}
	if n, err := s.ExpireSecretTransfers(); err != nil || n != 3 {
		t.Fatalf("expire %d %v", n, err)
	}
	if storedCiphertext(t, s, a.ID).Valid {
		t.Fatal("ciphertext kept after expiry")
	}
	if n, _ := s.ExpireSecretTransfers(); n != 0 {
		t.Fatalf("expired twice: %d", n)
	}
	if n, _ := s.PruneSecretTransfers(24 * time.Hour); n != 0 {
		t.Fatalf("pruned fresh rows: %d", n)
	}
	advance(s, 25*time.Hour)
	if n, _ := s.PruneSecretTransfers(24 * time.Hour); n != 3 {
		t.Fatalf("prune %d", n)
	}
}

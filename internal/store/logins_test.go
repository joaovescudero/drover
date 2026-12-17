package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

func storedCode(t *testing.T, s *Store, id string) sql.NullString {
	t.Helper()
	var c sql.NullString
	if err := s.db.QueryRow(`SELECT code FROM remote_logins WHERE id=?`, id).Scan(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

func newLogin(t *testing.T, s *Store, worker, project string) protocol.RemoteLogin {
	t.Helper()
	l, err := s.CreateLogin(worker, project, protocol.LoginModeSetupToken)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLoginLifecycle(t *testing.T) {
	s := openTest(t)
	l := newLogin(t, s, "w1", "acme")
	if l.Status != protocol.LoginPending || l.Worker != "w1" || l.Project != "acme" || !l.ExpiresAt.Equal(l.CreatedAt.Add(protocol.LoginTimeout)) {
		t.Fatalf("created %+v", l)
	}
	var active *ActiveLoginError
	if _, err := s.CreateLogin("w1", "acme", protocol.LoginModeLogin); !errors.As(err, &active) || active.ID != l.ID {
		t.Fatalf("second active login: %v", err)
	}
	newLogin(t, s, "w1", "beta")
	newLogin(t, s, "w2", "acme")
	if ps, _ := s.PendingLogins("w1"); len(ps) != 2 {
		t.Fatalf("pending %+v", ps)
	}
	if err := s.SetLoginURL(l.ID, "https://x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("url before start: %v", err)
	}
	if err := s.ClaimLogin(l.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimLogin(l.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("second claim: %v", err)
	}
	if err := s.ClaimLogin("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing claim: %v", err)
	}
	if err := s.SetLoginCode(l.ID, "early"); !errors.Is(err, ErrConflict) {
		t.Fatalf("code before url: %v", err)
	}
	if err := s.SetLoginURL(l.ID, "https://claude.ai/oauth/authorize?x"); err != nil {
		t.Fatal(err)
	}
	if got, code, err := s.TakeLoginCode(l.ID); err != nil || code != "" || got.Status != protocol.LoginAwaitingCode {
		t.Fatalf("take without code: %+v %q %v", got, code, err)
	}
	for _, c := range []string{"first#code", "second#code"} {
		if err := s.SetLoginCode(l.ID, c); err != nil {
			t.Fatal(err)
		}
	}
	got, code, err := s.TakeLoginCode(l.ID)
	if err != nil || code != "second#code" || got.Status != protocol.LoginVerifying || got.URL == "" {
		t.Fatalf("take: %+v %q %v", got, code, err)
	}
	if storedCode(t, s, l.ID).Valid {
		t.Fatal("code kept after take")
	}
	if _, code, _ := s.TakeLoginCode(l.ID); code != "" {
		t.Fatalf("code read twice: %q", code)
	}
	if err := s.SetLoginCode(l.ID, "late"); !errors.Is(err, ErrConflict) {
		t.Fatalf("code while verifying: %v", err)
	}
	if err := s.FinishLogin(l.ID, true, "", "set ai.oauth_token"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Login(l.ID); got.Status != protocol.LoginSucceeded || got.Warning != "set ai.oauth_token" || got.Error != "" {
		t.Fatalf("finished %+v", got)
	}
	if err := s.FinishLogin(l.ID, false, "x", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("finish twice: %v", err)
	}
	if err := s.CancelLogin(l.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel finished: %v", err)
	}
	again := newLogin(t, s, "w1", "acme")
	if err := s.ClaimLogin(again.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLoginURL(again.ID, "https://u"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLoginCode(again.ID, "pending#code"); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelLogin(again.ID); err != nil {
		t.Fatal(err)
	}
	if storedCode(t, s, again.ID).Valid {
		t.Fatal("code kept after cancel")
	}
	if got, _ := s.Login(again.ID); got.Status != protocol.LoginCancelled {
		t.Fatalf("cancelled %+v", got)
	}
	ls, err := s.Logins("w1", "acme")
	if err != nil || len(ls) != 2 || ls[0].ID != again.ID {
		t.Fatalf("list %+v %v", ls, err)
	}
	if all, _ := s.Logins("", ""); len(all) != 4 {
		t.Fatalf("all %d", len(all))
	}
	if none, _ := s.Logins("w9", ""); none == nil || len(none) != 0 {
		t.Fatalf("empty list %#v", none)
	}
}

func TestLoginExpiry(t *testing.T) {
	s := openTest(t)
	unclaimed := newLogin(t, s, "w1", "acme")
	claimed := newLogin(t, s, "w1", "beta")
	if err := s.ClaimLogin(claimed.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLoginURL(claimed.ID, "https://u"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLoginCode(claimed.ID, "c#d"); err != nil {
		t.Fatal(err)
	}
	advance(s, protocol.LoginClaimTimeout+time.Second)
	if got, _ := s.Login(unclaimed.ID); got.Status != protocol.LoginExpired {
		t.Fatalf("unclaimed after 2m reads as %s", got.Status)
	}
	if err := s.ClaimLogin(unclaimed.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("claim after 2m: %v", err)
	}
	if ps, _ := s.PendingLogins("w1"); len(ps) != 0 {
		t.Fatalf("pending after 2m %+v", ps)
	}
	if _, err := s.CreateLogin("w1", "acme", protocol.LoginModeSetupToken); err != nil {
		t.Fatalf("create over a stale pending login: %v", err)
	}
	if got, _ := s.Login(claimed.ID); got.Status != protocol.LoginAwaitingCode {
		t.Fatalf("claimed login expired early: %s", got.Status)
	}
	if n, err := s.ExpireLogins(); err != nil || n != 0 {
		t.Fatalf("expire before deadline: %d %v", n, err)
	}
	advance(s, protocol.LoginTimeout)
	if n, err := s.ExpireLogins(); err != nil || n != 2 {
		t.Fatalf("expire %d %v", n, err)
	}
	if storedCode(t, s, claimed.ID).Valid {
		t.Fatal("code kept after expiry")
	}
	if _, code, _ := s.TakeLoginCode(claimed.ID); code != "" {
		t.Fatal("code delivered after expiry")
	}
	if n, _ := s.DeleteOldLogins(24 * time.Hour); n != 0 {
		t.Fatalf("deleted fresh logins: %d", n)
	}
	advance(s, 25*time.Hour)
	if n, _ := s.DeleteOldLogins(24 * time.Hour); n != 3 {
		t.Fatalf("gc %d", n)
	}
}

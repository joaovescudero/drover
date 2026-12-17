package secrets

import (
	"bytes"
	"errors"
	"regexp"
	"testing"
)

var fingerprintRe = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$`)

func testMeta() TransferMeta {
	return TransferMeta{ID: "abc123", SrcWorker: "w1", SrcProject: "acme", DstWorker: "w2", DstProject: "beta", Keys: []string{"B", "A"}}
}

func TestFingerprint(t *testing.T) {
	pub := bytes.Repeat([]byte{7}, 32)
	fp := Fingerprint("abc123", pub)
	if !fingerprintRe.MatchString(fp) {
		t.Fatalf("format: %q", fp)
	}
	if fp != Fingerprint("abc123", bytes.Clone(pub)) {
		t.Fatal("not stable")
	}
	if fp != "JMB0-6WK0-5KHE" {
		t.Fatalf("known value changed: %q", fp)
	}
	for i := range 32 * 8 {
		p := bytes.Clone(pub)
		p[i/8] ^= 1 << (i % 8)
		if Fingerprint("abc123", p) == fp {
			t.Fatalf("bit %d of the pubkey does not change the fingerprint", i)
		}
	}
	if Fingerprint("abc124", pub) == fp || Fingerprint("abc12", pub) == fp {
		t.Fatal("id does not change the fingerprint")
	}
}

func TestSealOpen(t *testing.T) {
	priv, err := NewTransferKey()
	if err != nil {
		t.Fatal(err)
	}
	pt := []byte("A=1\r\nB=!rm -rf /\n")
	env, err := Seal(priv.PublicKey().Bytes(), testMeta(), pt)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(env, pt) || env[0] != 1 {
		t.Fatal("envelope leaks plaintext or has the wrong version")
	}
	m := testMeta()
	m.Keys = []string{"A", "B"}
	got, err := Open(priv, m, env)
	if err != nil || !bytes.Equal(got, pt) {
		t.Fatalf("roundtrip: %q %v", got, err)
	}
	for i := range env {
		bad := bytes.Clone(env)
		bad[i] ^= 0x01
		if _, err := Open(priv, testMeta(), bad); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("tamper at byte %d accepted", i)
		}
	}
	if _, err := Open(priv, testMeta(), env[:40]); !errors.Is(err, ErrDecrypt) {
		t.Fatal("truncated envelope accepted")
	}
	for name, mut := range map[string]func(*TransferMeta){
		"id":          func(m *TransferMeta) { m.ID = "abc124" },
		"src_worker":  func(m *TransferMeta) { m.SrcWorker = "w3" },
		"src_project": func(m *TransferMeta) { m.SrcProject = "x" },
		"dst_worker":  func(m *TransferMeta) { m.DstWorker = "w3" },
		"dst_project": func(m *TransferMeta) { m.DstProject = "x" },
		"keys":        func(m *TransferMeta) { m.Keys = []string{"A"} },
		"boundary":    func(m *TransferMeta) { m.SrcWorker, m.SrcProject = "w1\x00acme", "" },
	} {
		m := testMeta()
		mut(&m)
		if _, err := Open(priv, m, env); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("changed %s accepted", name)
		}
	}
	other, _ := NewTransferKey()
	if _, err := Open(other, testMeta(), env); !errors.Is(err, ErrDecrypt) {
		t.Fatal("other key accepted")
	}
	if _, err := Seal([]byte("short"), testMeta(), pt); err == nil {
		t.Fatal("short pubkey accepted")
	}
}

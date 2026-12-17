package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
	"strings"

	"github.com/joaovescudero/drover/internal/textutil"
)

const (
	transferInfo    = "drover secret-transfer v1"
	transferAADTag  = "drover-st-v1\x00"
	fingerprintTag  = "drover-st-fp-v1\x00"
	envelopeVersion = 0x01
	pubKeyLen       = 32
	nonceLen        = 12
	fingerprintLen  = 12
)

var ErrDecrypt = errors.New("decryption failed: payload was tampered with or not meant for this request")

type TransferMeta struct {
	ID         string
	SrcWorker  string
	SrcProject string
	DstWorker  string
	DstProject string
	Keys       []string
}

func (m TransferMeta) aad() []byte {
	keys := slices.Sorted(slices.Values(m.Keys))
	return []byte(transferAADTag + strings.Join([]string{m.ID, m.SrcWorker, m.SrcProject, m.DstWorker, m.DstProject, strings.Join(keys, ",")}, "\x00"))
}

func NewTransferKey() (*ecdh.PrivateKey, error) {
	return ecdh.X25519().GenerateKey(rand.Reader)
}

func transferAEAD(priv *ecdh.PrivateKey, peer *ecdh.PublicKey, srcPub, dstPub []byte) (cipher.AEAD, error) {
	shared, err := priv.ECDH(peer)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, shared, slices.Concat(srcPub, dstPub), transferInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func Seal(dstPub []byte, m TransferMeta, plaintext []byte) ([]byte, error) {
	peer, err := ecdh.X25519().NewPublicKey(dstPub)
	if err != nil {
		return nil, errors.New("invalid public key")
	}
	priv, err := NewTransferKey()
	if err != nil {
		return nil, err
	}
	srcPub := priv.PublicKey().Bytes()
	aead, err := transferAEAD(priv, peer, srcPub, dstPub)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+pubKeyLen+nonceLen+len(plaintext)+aead.Overhead())
	out = append(out, envelopeVersion)
	out = append(out, srcPub...)
	out = append(out, nonce...)
	return aead.Seal(out, nonce, plaintext, m.aad()), nil
}

func Open(priv *ecdh.PrivateKey, m TransferMeta, envelope []byte) ([]byte, error) {
	if len(envelope) < 1+pubKeyLen+nonceLen || envelope[0] != envelopeVersion {
		return nil, ErrDecrypt
	}
	srcPub := envelope[1 : 1+pubKeyLen]
	nonce := envelope[1+pubKeyLen : 1+pubKeyLen+nonceLen]
	peer, err := ecdh.X25519().NewPublicKey(srcPub)
	if err != nil {
		return nil, ErrDecrypt
	}
	aead, err := transferAEAD(priv, peer, srcPub, priv.PublicKey().Bytes())
	if err != nil {
		return nil, ErrDecrypt
	}
	pt, err := aead.Open(nil, nonce, envelope[1+pubKeyLen+nonceLen:], m.aad())
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

func Fingerprint(id string, pubkey []byte) string {
	h := sha256.New()
	h.Write([]byte(fingerprintTag + id + "\x00"))
	h.Write(pubkey)
	v := binary.BigEndian.Uint64(h.Sum(nil)[:8])
	out := make([]byte, fingerprintLen)
	for i := range out {
		out[i] = textutil.Crockford[(v>>(64-5*(i+1)))&31]
	}
	return textutil.GroupCode(string(out))
}

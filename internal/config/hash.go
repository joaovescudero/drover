package config

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"

	"github.com/joaovescudero/drover/internal/textutil"
)

func hashFiles(files map[string]string) string {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(files[k]))
		h.Write([]byte{0})
	}
	return textutil.ShortSHA(hex.EncodeToString(h.Sum(nil)))
}

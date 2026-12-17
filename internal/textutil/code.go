package textutil

import "strings"

const Crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func GroupCode(code string) string {
	if len(code) == 0 || len(code)%4 != 0 {
		return code
	}
	parts := make([]string, 0, len(code)/4)
	for i := 0; i < len(code); i += 4 {
		parts = append(parts, code[i:i+4])
	}
	return strings.Join(parts, "-")
}

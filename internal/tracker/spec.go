package tracker

import (
	"strings"

	"github.com/joaovescudero/drover/internal/config"
)

const (
	originalDetails    = "\n\n---\n<details><summary>Original description</summary>\n\n"
	originalDetailsEnd = "\n</details>"
	originalPlain      = "\n\n---\nOriginal description:\n\n"
)

func SpecDescription(cfg config.TrackerConfig, spec, original string) string {
	if cfg.Type == config.TrackerJira {
		return spec + originalPlain + original
	}
	return spec + originalDetails + original + originalDetailsEnd
}

func OriginalDescription(desc string) string {
	if _, rest, ok := strings.Cut(desc, originalDetails); ok {
		before, after, _ := strings.Cut(rest, originalDetailsEnd)
		return before + after
	}
	if _, rest, ok := strings.Cut(desc, originalPlain); ok {
		return rest
	}
	return desc
}

package vcs

import (
	"regexp"
	"strconv"

	"github.com/joaovescudero/drover/internal/model"
)

var prNumberRe = regexp.MustCompile(`/(?:pull|pulls|pull-requests|pullrequests)/(\d+)`)

func PRID(pr *model.PullRequest, url string) string {
	if pr != nil {
		if pr.ID != "" {
			return pr.ID
		}
		if pr.Number > 0 {
			return strconv.Itoa(pr.Number)
		}
	}
	if m := prNumberRe.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

const Marker = "<!-- drover -->"

func WithMarker(body string) string { return body + "\n\n" + Marker }

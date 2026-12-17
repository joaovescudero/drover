package config

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

const DefaultGitRef = "main"

var scpLikeRe = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[^/]`)

var ErrRemoteCredentials = errors.New("must not carry credentials")

func GitRemoteScheme(raw string) (string, error) {
	if !strings.Contains(raw, "://") && scpLikeRe.MatchString(raw) {
		return "ssh", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "", errors.New("is not a valid URL")
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass || u.Scheme != "ssh" {
			return "", ErrRemoteCredentials
		}
	}
	switch s := strings.ToLower(u.Scheme); s {
	case "https", "http":
		if u.Host == "" {
			return "", errors.New("has no host")
		}
		return s, nil
	case "ssh", "git+ssh":
		return "ssh", nil
	default:
		return s, nil
	}
}

func ValidGitRef(ref string) bool {
	return ref != "" && !strings.HasPrefix(ref, "-") && !strings.ContainsAny(ref, " \t\r\n~^:?*[\\") && !strings.Contains(ref, "..")
}

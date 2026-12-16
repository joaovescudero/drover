package client

import (
	"errors"
	"net/http"
)

func statusCode(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func IsConflict(err error) bool { return statusCode(err) == http.StatusConflict }

func IsNotFound(err error) bool { return statusCode(err) == http.StatusNotFound }

func IsTemporary(err error) bool {
	if err == nil {
		return false
	}
	code := statusCode(err)
	return code == 0 || code >= 500 || code == http.StatusTooManyRequests
}

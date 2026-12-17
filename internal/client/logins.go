package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/joaovescudero/drover/internal/protocol"
)

func (c *Client) CreateLogin(ctx context.Context, worker, project, mode string) (protocol.LoginCreated, error) {
	var out protocol.LoginCreated
	_, err := c.Do(ctx, http.MethodPost, Pathf("/api/workers/%s/projects/%s/login", worker, project), protocol.LoginStart{Mode: mode}, &out)
	return out, err
}

func (c *Client) Login(ctx context.Context, id string) (protocol.RemoteLogin, error) {
	var out protocol.RemoteLogin
	_, err := c.Do(ctx, http.MethodGet, Pathf("/api/logins/%s", id), nil, &out)
	return out, err
}

func (c *Client) Logins(ctx context.Context, worker, project string) ([]protocol.RemoteLogin, error) {
	out := []protocol.RemoteLogin{}
	q := url.Values{}
	if worker != "" {
		q.Set("worker", worker)
	}
	if project != "" {
		q.Set("project", project)
	}
	path := "/api/logins"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	_, err := c.Do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) SendLoginCode(ctx context.Context, id, code string) error {
	_, err := c.Do(ctx, http.MethodPost, Pathf("/api/logins/%s/code", id), protocol.LoginCode{Code: code}, nil)
	return err
}

func (c *Client) CancelLogin(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodDelete, Pathf("/api/logins/%s", id), nil, nil)
	return err
}

func (c *Client) StartLogin(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodPost, Pathf("/api/worker/logins/%s/start", id), struct{}{}, nil)
	return err
}

func (c *Client) SetLoginURL(ctx context.Context, id, loginURL string) error {
	_, err := c.Do(ctx, http.MethodPost, Pathf("/api/worker/logins/%s/url", id), protocol.LoginURL{URL: loginURL}, nil)
	return err
}

func (c *Client) PollLogin(ctx context.Context, id string) (protocol.LoginPoll, error) {
	var out protocol.LoginPoll
	_, err := c.Do(ctx, http.MethodGet, Pathf("/api/worker/logins/%s", id), nil, &out)
	return out, err
}

func LoginResultPath(id string) string { return Pathf("/api/worker/logins/%s/result", id) }

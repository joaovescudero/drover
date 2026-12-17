package client

import (
	"context"
	"net/http"

	"github.com/joaovescudero/drover/internal/protocol"
)

func (c *Client) CreateSecretTransfer(ctx context.Context, req protocol.SecretTransferRequest) (protocol.SecretTransfer, error) {
	var out protocol.SecretTransfer
	_, err := c.Do(ctx, http.MethodPost, "/api/worker/secret-transfers", req, &out)
	return out, err
}

func (c *Client) PendingSecretTransfers(ctx context.Context) ([]protocol.SecretTransfer, error) {
	out := []protocol.SecretTransfer{}
	_, err := c.Do(ctx, http.MethodGet, "/api/worker/secret-transfers", nil, &out)
	return out, err
}

func (c *Client) SecretTransfer(ctx context.Context, id string) (protocol.SecretTransfer, error) {
	var out protocol.SecretTransfer
	_, err := c.Do(ctx, http.MethodGet, Pathf("/api/worker/secret-transfers/%s", id), nil, &out)
	return out, err
}

func (c *Client) SendSecretTransfer(ctx context.Context, id, ciphertext string) error {
	_, err := c.Do(ctx, http.MethodPost, Pathf("/api/worker/secret-transfers/%s/payload", id), protocol.SecretTransferPayload{Ciphertext: ciphertext}, nil)
	return err
}

func (c *Client) RejectSecretTransfer(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodPost, Pathf("/api/worker/secret-transfers/%s/reject", id), struct{}{}, nil)
	return err
}

func (c *Client) AckSecretTransfer(ctx context.Context, id string, ok bool) error {
	_, err := c.Do(ctx, http.MethodPost, Pathf("/api/worker/secret-transfers/%s/ack", id), protocol.SecretTransferAck{OK: ok}, nil)
	return err
}

func (c *Client) CancelSecretTransfer(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodDelete, Pathf("/api/worker/secret-transfers/%s", id), nil, nil)
	return err
}

func (c *Client) SecretTransfers(ctx context.Context) ([]protocol.SecretTransfer, error) {
	out := []protocol.SecretTransfer{}
	_, err := c.Do(ctx, http.MethodGet, "/api/secret-transfers", nil, &out)
	return out, err
}

func (c *Client) AdminCancelSecretTransfer(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodDelete, Pathf("/api/secret-transfers/%s", id), nil, nil)
	return err
}

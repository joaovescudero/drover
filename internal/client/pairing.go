package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/joaovescudero/drover/internal/protocol"
)

func (c *Client) CreatePairing(ctx context.Context, req protocol.PairingRequest) (protocol.PairingResponse, error) {
	var out protocol.PairingResponse
	_, err := c.Do(ctx, http.MethodPost, "/api/workers/pairings", req, &out)
	return out, err
}

func (c *Client) Pairings(ctx context.Context) ([]protocol.PairingInfo, error) {
	out := []protocol.PairingInfo{}
	_, err := c.Do(ctx, http.MethodGet, "/api/workers/pairings", nil, &out)
	return out, err
}

func (c *Client) CancelPairing(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodDelete, Pathf("/api/workers/pairings/%s", id), nil, nil)
	return err
}

func (c *Client) RevokeWorkerToken(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodDelete, Pathf("/api/workers/%s/token", id), nil, nil)
	return err
}

func Pair(ctx context.Context, baseURL string, req protocol.PairRedeemRequest) (protocol.PairRedeemResponse, error) {
	var out protocol.PairRedeemResponse
	const path = "/api/pair"
	b, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return out, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: requestTimeout}).Do(hreq)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		e := statusError(http.MethodPost, path, resp.StatusCode, data)
		if !strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
			e.Msg = http.StatusText(resp.StatusCode)
		}
		if ra := resp.Header.Get("Retry-After"); ra != "" && resp.StatusCode == http.StatusTooManyRequests {
			e.Msg += " (retry after " + ra + "s)"
		}
		return out, e
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, errDecode
	}
	return out, nil
}

var errDecode = errors.New("POST /api/pair: unreadable response")

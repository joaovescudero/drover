package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/joaovescudero/drover/internal/clock"
	"github.com/joaovescudero/drover/internal/protocol"
)

const (
	ProductionURL = "https://api.push.apple.com"
	SandboxURL    = "https://api.sandbox.push.apple.com"
)

const (
	TokenTTL       = 45 * time.Minute
	RequestTimeout = 15 * time.Second
	MaxCollapseID  = 64
)

const (
	ReasonUnregistered           = "Unregistered"
	ReasonExpiredToken           = "ExpiredToken"
	ReasonBadDeviceToken         = "BadDeviceToken"
	ReasonDeviceTokenNotForTopic = "DeviceTokenNotForTopic"
	ReasonExpiredProviderToken   = "ExpiredProviderToken"
)

const (
	PushTypeAlert        = "alert"
	PushTypeLiveActivity = "liveactivity"
)

const (
	PriorityLow  = 5
	PriorityHigh = 10
)

type Notification struct {
	Token, Environment string
	CollapseID         string
	Expiration         time.Time
	Payload            []byte
	PushType           string
	Priority           int
}

type Result struct {
	Status     int
	Reason     string
	Timestamp  time.Time
	APNsID     string
	RetryAfter time.Duration
}

type Outcome int

const (
	Delivered Outcome = iota
	Retry
	DropToken
	DropIfStale
	Fatal
)

func classify(res Result, err error) Outcome {
	switch {
	case err != nil, res.Status == http.StatusTooManyRequests, res.Status >= 500:
		return Retry
	case res.Status == http.StatusOK:
		return Delivered
	case res.Status == http.StatusGone && (res.Reason == ReasonUnregistered || res.Reason == ReasonExpiredToken):
		return DropIfStale
	case res.Status == http.StatusBadRequest && (res.Reason == ReasonBadDeviceToken || res.Reason == ReasonDeviceTokenNotForTopic):
		return DropToken
	}
	return Fatal
}

const (
	MaxRetries    = 3
	backoffBase   = time.Second
	maxRetryAfter = time.Minute
)

func backoff(n int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(retryAfter, maxRetryAfter)
	}
	d := backoffBase << (n - 1)
	return d/2 + rand.N(d)
}

type Config struct {
	TeamID, KeyID, BundleID string
	Key                     *ecdsa.PrivateKey
}

func LoadKey(path string) (*ecdsa.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := jwt.ParseECPrivateKeyFromPEM(b)
	if err != nil {
		return nil, fmt.Errorf("%s: not a PEM ECDSA private key (APNs .p8): %v", path, err)
	}
	if k.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%s: key must use curve P-256", path)
	}
	return k, nil
}

type APNs struct {
	cfg Config

	Client        *http.Client
	ProductionURL string
	SandboxURL    string
	Now           func() time.Time
	Sleep         func(context.Context, time.Duration) error

	mu     sync.Mutex
	token  string
	issued time.Time
}

func NewAPNs(cfg Config) (*APNs, error) {
	switch {
	case cfg.TeamID == "":
		return nil, errors.New("team_id is required")
	case cfg.KeyID == "":
		return nil, errors.New("key_id is required")
	case cfg.BundleID == "":
		return nil, errors.New("bundle_id is required")
	case cfg.Key == nil:
		return nil, errors.New("key is required")
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     time.Hour,
	}
	return &APNs{
		cfg:           cfg,
		Client:        &http.Client{Transport: tr, Timeout: RequestTimeout},
		ProductionURL: ProductionURL,
		SandboxURL:    SandboxURL,
		Now:           time.Now,
		Sleep:         clock.Sleep,
	}, nil
}

func (a *APNs) providerToken() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.Now()
	if a.token != "" && now.Sub(a.issued) < TokenTTL {
		return a.token, nil
	}
	t := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"iss": a.cfg.TeamID, "iat": now.Unix()})
	t.Header["kid"] = a.cfg.KeyID
	s, err := t.SignedString(a.cfg.Key)
	if err != nil {
		return "", fmt.Errorf("sign provider token: %w", err)
	}
	a.token, a.issued = s, now
	return s, nil
}

func (a *APNs) invalidate(tok string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token == tok {
		a.token = ""
	}
}

func (a *APNs) Deliver(ctx context.Context, n Notification, onRetry func(Result, error, time.Duration)) (Result, Outcome, error) {
	for attempt := 0; ; attempt++ {
		res, err := a.Send(ctx, n)
		if ctx.Err() != nil {
			return res, Retry, ctx.Err()
		}
		out := classify(res, err)
		if out != Retry || attempt == MaxRetries {
			return res, out, err
		}
		d := backoff(attempt+1, res.RetryAfter)
		onRetry(res, err, d)
		if err := a.Sleep(ctx, d); err != nil {
			return res, Retry, err
		}
	}
}

func (a *APNs) Send(ctx context.Context, n Notification) (Result, error) {
	res, tok, err := a.send(ctx, n)
	if err == nil && res.Status == http.StatusForbidden && res.Reason == ReasonExpiredProviderToken {
		a.invalidate(tok)
		res, _, err = a.send(ctx, n)
	}
	return res, err
}

func (a *APNs) send(ctx context.Context, n Notification) (Result, string, error) {
	base := a.ProductionURL
	switch n.Environment {
	case protocol.DeviceEnvProduction:
	case protocol.DeviceEnvSandbox:
		base = a.SandboxURL
	default:
		return Result{}, "", fmt.Errorf("unknown environment %q", n.Environment)
	}
	tok, err := a.providerToken()
	if err != nil {
		return Result{}, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/3/device/"+url.PathEscape(n.Token), bytes.NewReader(n.Payload))
	if err != nil {
		return Result{}, tok, err
	}
	h := req.Header
	h.Set("authorization", "bearer "+tok)
	pushType, topic := n.PushType, a.cfg.BundleID
	if pushType == "" {
		pushType = PushTypeAlert
	}
	if pushType == PushTypeLiveActivity {
		topic += ".push-type.liveactivity"
	}
	prio := n.Priority
	if prio == 0 {
		prio = PriorityHigh
	}
	h.Set("apns-topic", topic)
	h.Set("apns-push-type", pushType)
	h.Set("apns-priority", strconv.Itoa(prio))
	h.Set("content-type", "application/json")
	if !n.Expiration.IsZero() {
		h.Set("apns-expiration", strconv.FormatInt(n.Expiration.Unix(), 10))
	}
	if id := n.CollapseID; id != "" {
		if len(id) > MaxCollapseID {
			id = id[:MaxCollapseID]
		}
		h.Set("apns-collapse-id", id)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return Result{}, tok, fmt.Errorf("apns request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	res := Result{Status: resp.StatusCode, APNsID: resp.Header.Get("apns-id")}
	if ra := strings.TrimSpace(resp.Header.Get("retry-after")); ra != "" {
		if sec, err := strconv.Atoi(ra); err == nil && sec > 0 {
			res.RetryAfter = time.Duration(sec) * time.Second
		}
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Reason    string `json:"reason"`
			Timestamp int64  `json:"timestamp"`
		}
		json.Unmarshal(body, &e)
		res.Reason = e.Reason
		if e.Timestamp > 0 {
			res.Timestamp = time.UnixMilli(e.Timestamp)
		}
	}
	return res, tok, nil
}

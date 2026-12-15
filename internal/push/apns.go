// Package push sends alert and Live Activity notifications to the iOS/macOS apps. APNs talks
// to Apple directly (HTTP/2, token-based auth with an ES256 JWT); Sender
// leaves room for a relay later.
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
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// APNs base URLs.
const (
	ProductionURL = "https://api.push.apple.com"
	SandboxURL    = "https://api.sandbox.push.apple.com"
)

// Device environments (protocol.DeviceEnv*).
const (
	EnvSandbox    = "sandbox"
	EnvProduction = "production"
)

const (
	// TokenTTL is how long a provider JWT is reused. Apple accepts one
	// between 20 and 60 minutes old and rejects refreshing more than once per
	// 20 minutes (TooManyProviderTokenUpdates).
	TokenTTL = 45 * time.Minute
	// RequestTimeout bounds one request to APNs.
	RequestTimeout = 15 * time.Second
	// MaxCollapseID is the APNs limit for apns-collapse-id.
	MaxCollapseID = 64
)

// APNs reasons the caller acts on.
const (
	ReasonUnregistered           = "Unregistered"
	ReasonExpiredToken           = "ExpiredToken"
	ReasonBadDeviceToken         = "BadDeviceToken"
	ReasonDeviceTokenNotForTopic = "DeviceTokenNotForTopic"
	ReasonExpiredProviderToken   = "ExpiredProviderToken"
	ReasonInvalidProviderToken   = "InvalidProviderToken"
)

// APNs push types (apns-push-type).
const (
	PushTypeAlert        = "alert"
	PushTypeLiveActivity = "liveactivity"
)

// APNs priorities (apns-priority).
const (
	PriorityLow  = 5  // delivered when convenient; does not use the Live Activity budget
	PriorityHigh = 10 // immediate
)

// Notification is one push to one token.
type Notification struct {
	Token, Environment string // environment: sandbox|production (of the device)
	CollapseID         string // run id
	Expiration         time.Time
	Payload            []byte // JSON <= MaxPayload bytes
	PushType           string // "" = alert
	Priority           int    // 0 = 10
}

// Result is APNs' answer to one request.
type Result struct {
	Status    int
	Reason    string
	Timestamp time.Time // 410: when the token stopped being valid
	APNsID    string
	// RetryAfter is the Retry-After header (429/503), 0 when absent.
	RetryAfter time.Duration
}

// Sender delivers one notification. err is a transport failure (no answer);
// any APNs answer, success or not, comes back in Result.
type Sender interface {
	Send(ctx context.Context, n Notification) (Result, error)
}

// Config identifies the provider: the .p8 key and who it belongs to.
type Config struct {
	TeamID, KeyID, BundleID string
	Key                     *ecdsa.PrivateKey
}

// LoadKey reads an APNs auth key (.p8: PEM, PKCS#8, ECDSA P-256).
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

// APNs sends directly to Apple. The exported fields may be changed after
// NewAPNs and before the first Send (tests point them to a fake server).
type APNs struct {
	cfg Config

	Client        *http.Client // shared: keeps the HTTP/2 connection open
	ProductionURL string
	SandboxURL    string
	Now           func() time.Time

	mu     sync.Mutex
	token  string
	issued time.Time
}

// NewAPNs validates cfg. It does not connect: the connection is opened by
// the first Send.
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
	}, nil
}

// providerToken returns the cached JWT, signing a new one when it is older
// than TokenTTL.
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

// invalidate drops the cached JWT if it is still tok (another send may have
// renewed it already).
func (a *APNs) invalidate(tok string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token == tok {
		a.token = ""
	}
}

// Send posts n. On 403 ExpiredProviderToken it signs a new JWT and tries
// once more; every other answer is returned as is.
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
	case EnvProduction:
	case EnvSandbox:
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
		// The *url.Error carries the URL, i.e. the device token: keep only
		// the cause.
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
			Timestamp int64  `json:"timestamp"` // ms since the epoch
		}
		json.Unmarshal(body, &e)
		res.Reason = e.Reason
		if e.Timestamp > 0 {
			res.Timestamp = time.UnixMilli(e.Timestamp)
		}
	}
	return res, tok, nil
}

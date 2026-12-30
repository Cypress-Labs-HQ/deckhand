package ghrest

import (
	"context"
	"crypto/rsa"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

// appTokenSource mints GitHub App installation tokens and caches each until
// shortly before it expires.
type appTokenSource struct {
	base           string
	clientID       string
	installationID int64
	key            *rsa.PrivateKey
	http           *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

// NewAppTokenSource authenticates as a GitHub App installation. apiBase is
// the API root (https://api.github.com for github.com).
func NewAppTokenSource(apiBase, clientID string, installationID int64, privateKeyPEM []byte) (TokenSource, error) {
	key, err := jwt.ParseRSAPrivateKeyFromPEM(privateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("github app private key: %w", err)
	}
	return &appTokenSource{
		base:           strings.TrimSuffix(apiBase, "/"),
		clientID:       clientID,
		installationID: installationID,
		key:            key,
		http:           &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// APIBase returns the API root for a GitHub org/repo URL.
func APIBase(githubURL string) (string, error) {
	base, _, err := parseTarget(githubURL)
	return base, err
}

func (a *appTokenSource) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Until(a.expires) > 5*time.Minute {
		return a.token, nil
	}
	now := time.Now()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)), // clock-skew slack
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
		Issuer:    a.clientID,
	}).SignedString(a.key)
	if err != nil {
		return "", fmt.Errorf("sign app jwt: %w", err)
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	url := fmt.Sprintf("%s/app/installations/%d/access_tokens", a.base, a.installationID)
	if err := doJSON(ctx, a.http, http.MethodPost, url, "Bearer "+signed, nil, &out); err != nil {
		return "", fmt.Errorf("github app installation token: %w", err)
	}
	a.token, a.expires = out.Token, out.ExpiresAt
	return a.token, nil
}

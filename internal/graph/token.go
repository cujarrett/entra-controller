package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
)

const (
	// Entra accepts a JWT-SVID as a client assertion only with this audience.
	entraAssertionAudience = "api://AzureADTokenExchange"

	graphScope = "https://graph.microsoft.com/.default"
)

// Token trades this pod's SPIFFE JWT-SVID for a Microsoft Graph access token, and caches it.
// No client secret exists, so there is none to leak or rotate.
type Token struct {
	TenantID string
	ClientID string

	// FetchSVID returns a signed JWT-SVID. SPIRESVID is the real one. Tests swap in a fake.
	FetchSVID func(ctx context.Context) (string, error)
	// TokenURL defaults to Entra's v2 token endpoint for TenantID.
	TokenURL string

	mu      sync.Mutex
	token   string
	expires time.Time
}

// SPIRESVID fetches a JWT-SVID from the SPIRE agent's Workload API socket.
func SPIRESVID(socket string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		svid, err := workloadapi.FetchJWTSVID(ctx,
			jwtsvid.Params{Audience: entraAssertionAudience},
			workloadapi.WithAddr("unix://"+socket))
		if err != nil {
			return "", fmt.Errorf("fetch JWT-SVID: %w", err)
		}
		return svid.Marshal(), nil
	}
}

// Get returns a cached token, or a fresh one when less than 5 minutes are left.
func (t *Token) Get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Until(t.expires) > 5*time.Minute {
		return t.token, nil
	}

	assertion, err := t.FetchSVID(ctx)
	if err != nil {
		return "", err
	}
	tokenURL := t.TokenURL
	if tokenURL == "" {
		tokenURL = "https://login.microsoftonline.com/" + url.PathEscape(t.TenantID) + "/oauth2/v2.0/token"
	}
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {t.ClientID},
		"scope":                 {graphScope},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("entra token request: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body); err != nil {
		return "", errors.New("entra token response is not valid JSON")
	}
	if resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		return "", fmt.Errorf("entra token request returned %d: %s", resp.StatusCode, body.Error)
	}

	t.token = body.AccessToken
	t.expires = time.Now().Add(time.Duration(body.ExpiresIn) * time.Second)
	return t.token, nil
}

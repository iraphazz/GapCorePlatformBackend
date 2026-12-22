package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GoogleVerifier turns the authorization code from the browser's Google popup
// into a verified identity. The code is exchanged server-side with the client
// secret, so the browser never handles tokens.
type GoogleVerifier interface {
	Verify(ctx context.Context, code string) (GoogleProfile, error)
}

type GoogleOAuth struct {
	ClientID     string
	ClientSecret string
	TokenURL     string // overridable in tests
	HTTP         *http.Client
}

func NewGoogleOAuth(clientID, secret string) *GoogleOAuth {
	return &GoogleOAuth{
		ClientID:     clientID,
		ClientSecret: secret,
		TokenURL:     "https://oauth2.googleapis.com/token",
		HTTP:         &http.Client{Timeout: 10 * time.Second},
	}
}

var ErrGoogleRejected = errors.New("google rejected the sign-in")

func (g *GoogleOAuth) Verify(ctx context.Context, code string) (GoogleProfile, error) {
	form := url.Values{
		"code":          {code},
		"client_id":     {g.ClientID},
		"client_secret": {g.ClientSecret},
		// The GIS popup code flow uses the special "postmessage" redirect URI.
		"redirect_uri": {"postmessage"},
		"grant_type":   {"authorization_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return GoogleProfile{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := g.HTTP.Do(req)
	if err != nil {
		return GoogleProfile{}, fmt.Errorf("google token endpoint: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return GoogleProfile{}, ErrGoogleRejected
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(res.Body).Decode(&tok); err != nil || tok.IDToken == "" {
		return GoogleProfile{}, ErrGoogleRejected
	}
	return parseIDToken(tok.IDToken, g.ClientID, time.Now())
}

// parseIDToken validates the claims of an ID token received *directly* from
// Google's token endpoint over TLS. Per OpenID Connect Core §3.1.3.7, TLS server
// validation may then replace signature checking; audience, issuer, expiry and
// e-mail verification are still enforced.
func parseIDToken(idToken, clientID string, now time.Time) (GoogleProfile, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return GoogleProfile{}, ErrGoogleRejected
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return GoogleProfile{}, ErrGoogleRejected
	}
	var c struct {
		Iss           string `json:"iss"`
		Aud           string `json:"aud"`
		Exp           int64  `json:"exp"`
		Sub           string `json:"sub"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Name          string `json:"name"`
		Picture       string `json:"picture"`
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return GoogleProfile{}, ErrGoogleRejected
	}
	switch {
	case c.Iss != "https://accounts.google.com" && c.Iss != "accounts.google.com",
		c.Aud != clientID,
		now.Unix() >= c.Exp,
		c.Sub == "",
		c.Email == "" || !c.EmailVerified:
		return GoogleProfile{}, ErrGoogleRejected
	}
	return GoogleProfile{Sub: c.Sub, Email: strings.ToLower(c.Email), Name: c.Name, Picture: c.Picture}, nil
}

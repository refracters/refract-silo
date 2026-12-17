package refract

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OAuth grant types Refract's authorization server accepts.
const (
	GrantDeviceCode   = "urn:ietf:params:oauth:grant-type:device_code"
	GrantRefreshToken = "refresh_token"
)

// OAuthError is an error answer from the token or device endpoints (RFC 6749
// section 5.2, RFC 8628 section 3.5). Code is the OAuth error code, such as
// authorization_pending; it is empty when the body was not an OAuth error.
type OAuthError struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *OAuthError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("Refract's authorization server answered %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("Refract's authorization server answered %d", e.Status)
}

// DeviceCode is the answer of the device authorization endpoint (RFC 8628).
type DeviceCode struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// TokenSet is a token endpoint answer.
type TokenSet struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// OAuthClient talks to Refract's authorization server.
type OAuthClient struct {
	BaseURL   string
	HTTP      *http.Client
	UserAgent string
}

// RequestDeviceCode starts the device flow for clientID with these scopes.
func (c *OAuthClient) RequestDeviceCode(ctx context.Context, clientID, scope string) (DeviceCode, error) {
	var out DeviceCode
	err := c.post(ctx, "/api/auth/device/code", url.Values{
		"client_id": {clientID},
		"scope":     {scope},
		"resource":  {APIResource},
	}, &out)
	if err != nil {
		return DeviceCode{}, err
	}
	if strings.TrimSpace(out.DeviceCode) == "" || strings.TrimSpace(out.UserCode) == "" {
		return DeviceCode{}, &OAuthError{Status: http.StatusOK, Code: "incomplete_device_code"}
	}
	return out, nil
}

// PollDeviceCode asks once whether the member approved the device code.
func (c *OAuthClient) PollDeviceCode(ctx context.Context, clientID, deviceCode string) (TokenSet, error) {
	return c.token(ctx, url.Values{
		"grant_type":  {GrantDeviceCode},
		"device_code": {deviceCode},
		"client_id":   {clientID},
	})
}

// Refresh exchanges a refresh token for a new token pair. Refresh tokens
// rotate: the answer's refresh token replaces the one sent.
func (c *OAuthClient) Refresh(ctx context.Context, clientID, refreshToken string) (TokenSet, error) {
	return c.token(ctx, url.Values{
		"grant_type":    {GrantRefreshToken},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
	})
}

func (c *OAuthClient) token(ctx context.Context, form url.Values) (TokenSet, error) {
	var out TokenSet
	if err := c.post(ctx, "/api/auth/oauth2/token", form, &out); err != nil {
		return TokenSet{}, err
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return TokenSet{}, &OAuthError{Status: http.StatusOK, Code: "missing_access_token"}
	}
	return out, nil
}

func (c *OAuthClient) post(ctx context.Context, path string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+path, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return &TransportError{Op: "POST " + path, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	if err != nil {
		return &TransportError{Op: "reading " + path, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		oauthErr := &OAuthError{Status: resp.StatusCode, RetryAfter: RetryAfter(resp.Header, time.Now())}
		var body struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &body) == nil {
			oauthErr.Code = safeToken(body.Error, 64)
		}
		return oauthErr
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &TransportError{Op: "decoding " + path, Err: err}
	}
	return nil
}

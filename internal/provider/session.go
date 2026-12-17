package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/refracters/refract-silo/internal/refract"
)

const (
	// A 429 whose Retry-After is at most this long is waited out inside the
	// call; a longer one goes back to Silo, which defers the connection.
	maxInlineRateWait = 10 * time.Second
	maxRateRetries    = 2
	// A call stops starting Refract requests when less than this is left
	// before the host's deadline, so its answer still reaches the host.
	callReserve = 15 * time.Second
)

// session is one RPC's view of a connection: its settings, its credential and,
// when the RPC can hand credentials back to the host, the right to refresh.
type session struct {
	s          *Server
	cfg        settings
	creds      *pluginv1.WatchSyncCredentials
	canRefresh bool
	// updated is set when the session refreshed the credential; the response
	// must carry it back so the host stores the rotated refresh token.
	updated *pluginv1.WatchSyncCredentials
	client  *refract.Client
}

func (s *Server) newSession(ctx *pluginv1.WatchSyncAuthenticatedContext, canRefresh bool) (*session, *pluginv1.WatchSyncFault) {
	cfg, cfgFault := readSettings(ctx.GetProviderConfig())
	if cfgFault != nil {
		return nil, cfgFault
	}
	creds := ctx.GetCredentials()
	if strings.TrimSpace(creds.GetAccessToken()) == "" {
		return nil, fault(codeInvalidCred, msgReconnect)
	}
	return &session{
		s:          s,
		cfg:        cfg,
		creds:      creds,
		canRefresh: canRefresh,
		client:     s.api(cfg, creds.GetAccessToken()),
	}, nil
}

// do sends one request. A 401 refreshes the credential once, when the session
// may, and sends the request again. A short 429 is waited out. A 401 that
// stays, or a refresh Refract refuses, is a connectionError.
func (ss *session) do(ctx context.Context, req refract.Request, out any) (refract.Response, error) {
	refreshed := false
	rateRetries := 0
	for {
		if err := ss.checkTime(ctx); err != nil {
			return refract.Response{}, err
		}
		resp, err := ss.client.Do(ctx, req, out)
		if err == nil {
			return resp, nil
		}
		apiErr, ok := refract.AsAPIError(err)
		if !ok {
			return refract.Response{}, err
		}
		switch apiErr.Status {
		case http.StatusUnauthorized:
			if refreshed || !ss.canRefresh || strings.TrimSpace(ss.creds.GetRefreshToken()) == "" {
				return refract.Response{}, &connectionError{fault: fault(codeInvalidCred, msgReconnect)}
			}
			if refreshErr := ss.refresh(ctx); refreshErr != nil {
				return refract.Response{}, refreshErr
			}
			refreshed = true
			continue
		case http.StatusTooManyRequests:
			wait := apiErr.RetryAfter
			if wait <= 0 {
				wait = time.Second
			}
			ss.client.Limiter.BlockFor(wait)
			if rateRetries >= maxRateRetries || wait > maxInlineRateWait || !ss.hasTime(ctx, wait) {
				return refract.Response{}, err
			}
			rateRetries++
			if sleepErr := ss.s.sleep(ctx, wait); sleepErr != nil {
				return refract.Response{}, err
			}
			continue
		}
		return refract.Response{}, err
	}
}

// refresh exchanges the refresh token and switches the session to the new
// access token. Refract rotates refresh tokens, so the new pair must reach
// the host: ss.updated carries it.
func (ss *session) refresh(ctx context.Context) error {
	tokens, err := ss.s.oauth(ss.cfg).Refresh(ctx, ss.cfg.clientID, ss.creds.GetRefreshToken())
	if err != nil {
		var oauthErr *refract.OAuthError
		if errors.As(err, &oauthErr) {
			switch {
			case oauthErr.Status == http.StatusTooManyRequests:
				return &refract.APIError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", RetryAfter: oauthErr.RetryAfter}
			case oauthErr.Status >= 500:
				return &refract.APIError{Status: oauthErr.Status, Code: "UNAVAILABLE", RetryAfter: oauthErr.RetryAfter}
			}
			return &connectionError{fault: fault(codeInvalidCred, msgReconnect)}
		}
		return err
	}
	updated := credentialsFromTokens(tokens, ss.s.now(), ss.creds.GetRefreshToken())
	ss.creds = updated
	ss.updated = updated
	ss.client = ss.s.api(ss.cfg, updated.GetAccessToken())
	return nil
}

func (ss *session) hasTime(ctx context.Context, need time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return deadline.Sub(ss.s.now()) > need+callReserve
}

func (ss *session) checkTime(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ss.hasTime(ctx, 0) {
		return context.DeadlineExceeded
	}
	return nil
}

// credentialsFromTokens turns a token answer into a complete credential. An
// answer without a refresh token keeps the one sent.
func credentialsFromTokens(tokens refract.TokenSet, now time.Time, previousRefresh string) *pluginv1.WatchSyncCredentials {
	creds := &pluginv1.WatchSyncCredentials{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		TokenType:    tokens.TokenType,
		Scopes:       strings.Fields(tokens.Scope),
	}
	if creds.RefreshToken == "" {
		creds.RefreshToken = previousRefresh
	}
	if creds.TokenType == "" {
		creds.TokenType = "Bearer"
	}
	if tokens.ExpiresIn > 0 {
		creds.ExpiresAt = timestamp(now.Add(time.Duration(tokens.ExpiresIn) * time.Second))
	}
	return creds
}

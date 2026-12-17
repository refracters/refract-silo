package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/refracters/refract-silo/internal/refract"
)

const (
	defaultDeviceInterval = 5 * time.Second
	defaultDeviceLifetime = 10 * time.Minute
	slowDownStep          = 5 * time.Second
	apiKeyPrefix          = "rfk_"
)

// deviceState is the plugin's own flow data for one device authorization.
// The host keeps it encrypted and hands it back on every poll. The flow stays
// bound to the address and client it started with, even if an administrator
// changes the settings meanwhile.
type deviceState struct {
	DeviceCode      string `json:"dc"`
	ClientID        string `json:"cid"`
	BaseURL         string `json:"base"`
	IntervalSeconds int    `json:"iv"`
}

// deviceService implements WatchSyncDeviceAuthorizationService.
type deviceService struct {
	pluginv1.UnimplementedWatchSyncDeviceAuthorizationServiceServer
	s *Server
}

// DeviceAuthorization returns the device-code service of this server.
func (s *Server) DeviceAuthorization() pluginv1.WatchSyncDeviceAuthorizationServiceServer {
	return &deviceService{s: s}
}

func (d *deviceService) Start(ctx context.Context, req *pluginv1.WatchSyncDeviceAuthorizationServiceStartRequest) (*pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse, error) {
	cfg, cfgFault := readSettings(req.GetProviderConfig())
	if cfgFault != nil {
		return &pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse{Fault: cfgFault}, nil
	}
	code, err := d.s.oauth(cfg).RequestDeviceCode(ctx, cfg.clientID, DeviceScopes)
	if err != nil {
		return &pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse{Fault: authServerFault(err, "start the sign-in")}, nil
	}
	interval := time.Duration(code.Interval) * time.Second
	if interval <= 0 {
		interval = defaultDeviceInterval
	}
	lifetime := time.Duration(code.ExpiresIn) * time.Second
	if lifetime <= 0 {
		lifetime = defaultDeviceLifetime
	}
	state, err := json.Marshal(deviceState{
		DeviceCode:      code.DeviceCode,
		ClientID:        cfg.clientID,
		BaseURL:         cfg.baseURL,
		IntervalSeconds: int(interval / time.Second),
	})
	if err != nil {
		return nil, err
	}
	verification := strings.TrimSpace(code.VerificationURI)
	if verification == "" {
		verification = cfg.baseURL + "/device"
	}
	return &pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse{
		UserCode:                code.UserCode,
		VerificationUrl:         verification,
		VerificationUrlComplete: strings.TrimSpace(code.VerificationURIComplete),
		ProviderState:           state,
		PollingInterval:         durationpb.New(interval),
		ExpiresAt:               timestamp(d.s.now().Add(lifetime)),
	}, nil
}

func (d *deviceService) Poll(ctx context.Context, req *pluginv1.WatchSyncDeviceAuthorizationServicePollRequest) (*pluginv1.WatchSyncDeviceAuthorizationServicePollResponse, error) {
	var state deviceState
	if err := json.Unmarshal(req.GetProviderState(), &state); err != nil || state.DeviceCode == "" || state.BaseURL == "" || state.ClientID == "" {
		return &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{
			Status: pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_EXPIRED,
			Fault:  fault(codeInvalidReq, "This Refract sign-in can no longer be read. Start again."),
		}, nil
	}
	cfg := settings{baseURL: state.BaseURL, clientID: state.ClientID}
	tokens, err := d.s.oauth(cfg).PollDeviceCode(ctx, cfg.clientID, state.DeviceCode)
	if err != nil {
		var oauthErr *refract.OAuthError
		if errors.As(err, &oauthErr) {
			switch oauthErr.Code {
			case "authorization_pending":
				return &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{
					Status: pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_PENDING,
				}, nil
			case "slow_down":
				interval := time.Duration(state.IntervalSeconds)*time.Second + slowDownStep
				if interval <= slowDownStep {
					interval = defaultDeviceInterval + slowDownStep
				}
				state.IntervalSeconds = int(interval / time.Second)
				next, marshalErr := json.Marshal(state)
				if marshalErr != nil {
					return nil, marshalErr
				}
				return &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{
					Status:          pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_PENDING,
					ProviderState:   next,
					PollingInterval: durationpb.New(interval),
				}, nil
			case "access_denied":
				return &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{
					Status: pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_DENIED,
					Fault:  fault(codePermission, "The Refract account refused to connect Silo."),
				}, nil
			case "expired_token", "invalid_grant":
				return &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{
					Status: pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_EXPIRED,
					Fault:  fault(codePermanent, "The Refract code expired before it was approved. Start again."),
				}, nil
			}
		}
		return &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{
			Status: pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_PENDING,
			Fault:  authServerFault(err, "finish the sign-in"),
		}, nil
	}
	creds := credentialsFromTokens(tokens, d.s.now(), "")
	response := &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{
		Status:      pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_AUTHORIZED,
		Credentials: creds,
	}
	// The account is a courtesy: the credential is what the host must keep,
	// and it reads the account again with GetAccount.
	if member, err := d.s.me(ctx, cfg, creds.GetAccessToken()); err == nil {
		response.Account = accountFromMember(member)
	}
	return response, nil
}

// authServerFault maps a failure of the device or token endpoints. A wrong
// address or client is INVALID_REQUEST: Silo shows that message to the
// administrator, where it shows a PERMANENT fault only as a server error.
func authServerFault(err error, action string) *pluginv1.WatchSyncFault {
	var oauthErr *refract.OAuthError
	if errors.As(err, &oauthErr) {
		switch {
		case oauthErr.Status == http.StatusTooManyRequests:
			return faultWithRetry(codeRateLimited, "Refract asked to wait before trying to "+action+" again.", oauthErr.RetryAfter)
		case oauthErr.Status >= 500 || oauthErr.Code == "temporarily_unavailable":
			return faultWithRetry(codeTemporary, "Refract could not "+action+" right now.", oauthErr.RetryAfter)
		case oauthErr.Code == "invalid_client" || oauthErr.Code == "unauthorized_client":
			return fault(codeInvalidReq, "Refract does not recognise this plugin's client ("+oauthErr.Code+"). Check the client ID in the plugin settings, or update the plugin.")
		case oauthErr.Status == http.StatusNotFound:
			return fault(codeInvalidReq, "This Refract address does not offer device sign-in (404). Check the Refract address in the plugin settings.")
		case oauthErr.Code == "invalid_scope":
			return fault(codeInvalidReq, "Refract refused the permissions this plugin asks for (invalid_scope). Update the plugin.")
		}
		return fault(codePermanent, "Refract could not "+action+": "+oauthErr.Error()+".")
	}
	return fault(codeTemporary, msgUnreachable)
}

// ExchangeAPIKey checks a personal key (rfk_…) and returns it as the
// connection's credential.
func (s *Server) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	cfg, cfgFault := readSettings(req.GetProviderConfig())
	if cfgFault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: cfgFault}, nil
	}
	key := strings.TrimSpace(req.GetApiKey())
	if !strings.HasPrefix(key, apiKeyPrefix) || len(key) <= len(apiKeyPrefix) || strings.ContainsAny(key, " \t\r\n") {
		return &pluginv1.WatchSyncCredentialResponse{
			Fault: fault(codeInvalidReq, "A Refract personal key starts with rfk_. Create one in the Refract app: Settings, Connections, Personal keys."),
		}, nil
	}
	member, err := s.me(ctx, cfg, key)
	if err != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: accountFault(err, true)}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: &pluginv1.WatchSyncCredentials{AccessToken: key, TokenType: "Bearer"},
		Account:     accountFromMember(member),
	}, nil
}

// RefreshCredentials exchanges the connection's refresh token. Refract
// rotates refresh tokens: the answer replaces both.
func (s *Server) RefreshCredentials(ctx context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	cfg, cfgFault := readSettings(req.GetContext().GetProviderConfig())
	if cfgFault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: cfgFault}, nil
	}
	refreshToken := strings.TrimSpace(req.GetContext().GetCredentials().GetRefreshToken())
	if refreshToken == "" {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault(codeInvalidCred, msgReconnect)}, nil
	}
	tokens, err := s.oauth(cfg).Refresh(ctx, cfg.clientID, refreshToken)
	if err != nil {
		var oauthErr *refract.OAuthError
		if errors.As(err, &oauthErr) && oauthErr.Status != http.StatusTooManyRequests && oauthErr.Status < 500 {
			return &pluginv1.WatchSyncCredentialResponse{Fault: fault(codeInvalidCred, msgReconnect)}, nil
		}
		return &pluginv1.WatchSyncCredentialResponse{Fault: authServerFault(err, "renew the connection")}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{Credentials: credentialsFromTokens(tokens, s.now(), refreshToken)}, nil
}

// GetAccount reads the member the credential acts for. It cannot hand a
// refreshed credential back, so it never refreshes: an expired token is
// INVALID_CREDENTIAL, and the host refreshes before it calls again.
func (s *Server) GetAccount(ctx context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	cfg, cfgFault := readSettings(req.GetContext().GetProviderConfig())
	if cfgFault != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: cfgFault}, nil
	}
	token := strings.TrimSpace(req.GetContext().GetCredentials().GetAccessToken())
	if token == "" {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: fault(codeInvalidCred, msgReconnect)}, nil
	}
	member, err := s.me(ctx, cfg, token)
	if err != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: accountFault(err, false)}, nil
	}
	return &pluginv1.WatchSyncGetAccountResponse{Account: accountFromMember(member)}, nil
}

func (s *Server) me(ctx context.Context, cfg settings, token string) (refract.Member, error) {
	var member refract.Member
	_, err := s.api(cfg, token).Do(ctx, refract.Request{Method: http.MethodGet, Path: "/v1/me"}, &member)
	if err != nil {
		return refract.Member{}, err
	}
	if strings.TrimSpace(member.ID) == "" {
		return refract.Member{}, &refract.TransportError{Op: "decoding /v1/me", Err: errors.New("no member id")}
	}
	return member, nil
}

func accountFault(err error, apiKey bool) *pluginv1.WatchSyncFault {
	if apiErr, ok := refract.AsAPIError(err); ok {
		switch {
		case apiErr.Status == http.StatusUnauthorized && apiKey:
			return fault(codeInvalidCred, "Refract refused this key. Check that it was copied whole and has not been revoked or expired.")
		case apiErr.Status == http.StatusUnauthorized:
			return fault(codeInvalidCred, msgReconnect)
		case apiErr.Status == http.StatusForbidden:
			return fault(codePermission, "The Refract credential cannot read the profile: it needs the profile:read permission.")
		case apiErr.Status == http.StatusTooManyRequests:
			return faultWithRetry(codeRateLimited, msgRateLimited, apiErr.RetryAfter)
		case apiErr.Status >= 500:
			return faultWithRetry(codeTemporary, msgUnavailable, apiErr.RetryAfter)
		case apiErr.Status == http.StatusNotFound:
			return fault(codeInvalidReq, "This address does not serve Refract's API (404). Check the Refract address in the plugin settings.")
		}
		return fault(codePermanent, apiErr.Error()+".")
	}
	return fault(codeTemporary, msgUnreachable)
}

func accountFromMember(member refract.Member) *pluginv1.WatchSyncAccount {
	return &pluginv1.WatchSyncAccount{
		ExternalSubject: member.ID,
		Username:        deref(member.Username),
		DisplayName:     deref(member.DisplayName),
		AvatarUrl:       deref(member.AvatarURL),
		ProfileUrl:      deref(member.ProfileURL),
	}
}

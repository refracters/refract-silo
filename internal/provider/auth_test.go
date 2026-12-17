package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/refracters/refract-silo/internal/refract"
)

var member = map[string]any{
	"id": "member-1", "username": "florent", "display_name": "Florent", "avatar_url": nil,
	"profile_url": "https://getrefract.app/u/florent", "locale": "en", "timezone": "Europe/Paris",
}

func (h *harness) startDevice(t *testing.T) *pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse {
	t.Helper()
	resp, err := h.server.DeviceAuthorization().Start(context.Background(), &pluginv1.WatchSyncDeviceAuthorizationServiceStartRequest{
		CapabilityId: "refract", ProviderConfig: h.config(),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return resp
}

func (h *harness) poll(t *testing.T, state []byte) *pluginv1.WatchSyncDeviceAuthorizationServicePollResponse {
	t.Helper()
	resp, err := h.server.DeviceAuthorization().Poll(context.Background(), &pluginv1.WatchSyncDeviceAuthorizationServicePollRequest{
		CapabilityId: "refract", ProviderConfig: h.config(), ProviderState: state,
	})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	return resp
}

func (h *harness) deviceCode() {
	h.fake.reply(http.MethodPost, "/api/auth/device/code", http.StatusOK, map[string]any{
		"device_code": "dev-code", "user_code": "ABCD-EFGH",
		"verification_uri": h.fake.server.URL + "/device", "verification_uri_complete": h.fake.server.URL + "/device?user_code=ABCD-EFGH",
		"expires_in": 600, "interval": 5,
	})
}

func TestDeviceStartAsksRefractForACode(t *testing.T) {
	h := newHarness(t)
	h.deviceCode()
	resp := h.startDevice(t)
	if resp.GetFault() != nil {
		t.Fatalf("unexpected fault %v", resp.GetFault())
	}
	if resp.GetUserCode() != "ABCD-EFGH" || resp.GetVerificationUrl() != h.fake.server.URL+"/device" {
		t.Fatalf("unexpected answer %v", resp)
	}
	if resp.GetPollingInterval().AsDuration() != 5*time.Second {
		t.Fatalf("interval %v", resp.GetPollingInterval().AsDuration())
	}
	if got := resp.GetExpiresAt().AsTime(); !got.Equal(h.clock.Now().Add(10 * time.Minute)) {
		t.Fatalf("expires at %v", got)
	}
	call := h.fake.calls(http.MethodPost, "/api/auth/device/code")[0]
	if call.Form.Get("client_id") != DefaultClientID || call.Form.Get("scope") != DeviceScopes || call.Form.Get("resource") != "https://getrefract.app/v1" {
		t.Fatalf("unexpected form %v", call.Form)
	}
	var state deviceState
	if err := json.Unmarshal(resp.GetProviderState(), &state); err != nil || state.DeviceCode != "dev-code" || state.BaseURL != h.fake.server.URL {
		t.Fatalf("provider state %s (%v)", resp.GetProviderState(), err)
	}
}

func TestDeviceStartReportsAnAuthorizationServerWithoutDeviceFlow(t *testing.T) {
	h := newHarness(t)
	resp := h.startDevice(t) // no route: 404
	if resp.GetFault().GetCode() != codeInvalidReq || !strings.Contains(resp.GetFault().GetSafeMessage(), "404") {
		t.Fatalf("fault %v", resp.GetFault())
	}
	h.fake.on(http.MethodPost, "/api/auth/device/code", oauthError(http.StatusBadRequest, "invalid_client"))
	resp = h.startDevice(t)
	if resp.GetFault().GetCode() != codeInvalidReq || !strings.Contains(resp.GetFault().GetSafeMessage(), "invalid_client") {
		t.Fatalf("fault %v", resp.GetFault())
	}
	if strings.Contains(resp.GetFault().GetSafeMessage(), "secret detail") {
		t.Fatal("the fault repeats the response body")
	}
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusBadRequest} {
		h.fake.on(http.MethodPost, "/api/auth/device/code", oauthError(status, "temporarily_unavailable"))
		if resp = h.startDevice(t); resp.GetFault().GetCode() != codeTemporary {
			t.Fatalf("%d temporarily_unavailable: fault %v", status, resp.GetFault())
		}
	}
}

func TestDevicePollStates(t *testing.T) {
	h := newHarness(t)
	h.deviceCode()
	state := h.startDevice(t).GetProviderState()

	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadRequest, "authorization_pending"))
	if resp := h.poll(t, state); resp.GetStatus() != pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_PENDING || resp.GetFault() != nil {
		t.Fatalf("pending: %v", resp)
	}
	call := h.fake.calls(http.MethodPost, "/api/auth/oauth2/token")[0]
	if call.Form.Get("grant_type") != refract.GrantDeviceCode || call.Form.Get("device_code") != "dev-code" || call.Form.Get("client_id") != DefaultClientID {
		t.Fatalf("token form %v", call.Form)
	}

	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadRequest, "slow_down"))
	resp := h.poll(t, state)
	if resp.GetStatus() != pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_PENDING ||
		resp.GetPollingInterval().AsDuration() != 10*time.Second || len(resp.GetProviderState()) == 0 {
		t.Fatalf("slow_down: %v", resp)
	}
	if again := h.poll(t, resp.GetProviderState()); again.GetPollingInterval().AsDuration() != 15*time.Second {
		t.Fatalf("second slow_down: %v", again.GetPollingInterval().AsDuration())
	}

	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadRequest, "access_denied"))
	if resp := h.poll(t, state); resp.GetStatus() != pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_DENIED {
		t.Fatalf("denied: %v", resp)
	}
	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadRequest, "expired_token"))
	if resp := h.poll(t, state); resp.GetStatus() != pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_EXPIRED {
		t.Fatalf("expired: %v", resp)
	}
	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusServiceUnavailable, ""))
	if resp := h.poll(t, state); resp.GetStatus() != pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_PENDING || resp.GetFault().GetCode() != codeTemporary {
		t.Fatalf("unavailable: %v", resp)
	}
	if resp := h.poll(t, []byte("not json")); resp.GetStatus() != pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_EXPIRED {
		t.Fatalf("bad state: %v", resp)
	}
}

func TestDevicePollAuthorizedReturnsCredentialsAndAccount(t *testing.T) {
	h := newHarness(t)
	h.deviceCode()
	state := h.startDevice(t).GetProviderState()
	h.fake.reply(http.MethodPost, "/api/auth/oauth2/token", http.StatusOK, map[string]any{
		"access_token": "access-new", "refresh_token": "refresh-new", "token_type": "Bearer", "expires_in": 3600,
		"scope": "profile:read library:write",
	})
	h.fake.reply(http.MethodGet, "/v1/me", http.StatusOK, member)
	resp := h.poll(t, state)
	if resp.GetStatus() != pluginv1.WatchSyncDeviceAuthorizationStatus_WATCH_SYNC_DEVICE_AUTHORIZATION_STATUS_AUTHORIZED {
		t.Fatalf("status %v", resp.GetStatus())
	}
	creds := resp.GetCredentials()
	if creds.GetAccessToken() != "access-new" || creds.GetRefreshToken() != "refresh-new" ||
		!creds.GetExpiresAt().AsTime().Equal(h.clock.Now().Add(time.Hour)) || len(creds.GetScopes()) != 2 {
		t.Fatalf("credentials %v", creds)
	}
	if resp.GetAccount().GetExternalSubject() != "member-1" || resp.GetAccount().GetUsername() != "florent" {
		t.Fatalf("account %v", resp.GetAccount())
	}
	if me := h.fake.calls(http.MethodGet, "/v1/me"); len(me) != 1 || me[0].Token != "access-new" {
		t.Fatalf("/v1/me calls %v", me)
	}
}

func TestExchangeAPIKey(t *testing.T) {
	h := newHarness(t)
	exchange := func(key string) *pluginv1.WatchSyncCredentialResponse {
		resp, err := h.server.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
			CapabilityId: "refract-key", ProviderConfig: h.config(), ApiKey: key,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := exchange("not-a-key"); resp.GetFault().GetCode() != codeInvalidReq {
		t.Fatalf("bad prefix: %v", resp)
	}
	if len(h.fake.all()) != 0 {
		t.Fatal("a malformed key reached Refract")
	}
	h.fake.reply(http.MethodGet, "/v1/me", http.StatusOK, member)
	resp := exchange("  rfk_secret  ")
	if resp.GetFault() != nil || resp.GetCredentials().GetAccessToken() != "rfk_secret" || resp.GetAccount().GetExternalSubject() != "member-1" {
		t.Fatalf("valid key: %v", resp)
	}
	if call := h.fake.calls(http.MethodGet, "/v1/me")[0]; call.Token != "rfk_secret" {
		t.Fatalf("token sent %q", call.Token)
	}
	h.fake.on(http.MethodGet, "/v1/me", problemHandler(http.StatusUnauthorized, "INVALID_TOKEN", ""))
	if resp := exchange("rfk_revoked"); resp.GetFault().GetCode() != codeInvalidCred {
		t.Fatalf("revoked: %v", resp)
	}
	h.fake.on(http.MethodGet, "/v1/me", problemHandler(http.StatusForbidden, "INSUFFICIENT_SCOPE", ""))
	if resp := exchange("rfk_narrow"); resp.GetFault().GetCode() != codePermission {
		t.Fatalf("scope: %v", resp)
	}
}

func TestRefreshCredentials(t *testing.T) {
	h := newHarness(t)
	refresh := func(refreshToken string) *pluginv1.WatchSyncCredentialResponse {
		ctx := h.authCtx(nil)
		ctx.Credentials.RefreshToken = refreshToken
		resp, err := h.server.RefreshCredentials(context.Background(), &pluginv1.WatchSyncRefreshCredentialsRequest{Context: ctx})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := refresh(""); resp.GetFault().GetCode() != codeInvalidCred {
		t.Fatalf("no refresh token: %v", resp)
	}
	h.fake.reply(http.MethodPost, "/api/auth/oauth2/token", http.StatusOK, map[string]any{
		"access_token": "access-2", "refresh_token": "refresh-2", "expires_in": 3600,
	})
	resp := refresh("refresh-1")
	if resp.GetCredentials().GetAccessToken() != "access-2" || resp.GetCredentials().GetRefreshToken() != "refresh-2" || resp.GetCredentials().GetTokenType() != "Bearer" {
		t.Fatalf("refresh: %v", resp)
	}
	form := h.fake.calls(http.MethodPost, "/api/auth/oauth2/token")[0].Form
	if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "refresh-1" || form.Get("client_id") != DefaultClientID {
		t.Fatalf("form %v", form)
	}
	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadRequest, "invalid_grant"))
	if resp := refresh("refresh-1"); resp.GetFault().GetCode() != codeInvalidCred {
		t.Fatalf("invalid_grant: %v", resp)
	}
	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadGateway, ""))
	if resp := refresh("refresh-1"); resp.GetFault().GetCode() != codeTemporary {
		t.Fatalf("502: %v", resp)
	}
	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limited"})
	})
	if resp := refresh("refresh-1"); resp.GetFault().GetCode() != codeRateLimited || resp.GetFault().GetRetryAfter().AsDuration() != 30*time.Second {
		t.Fatalf("429: %v", resp)
	}
}

func TestGetAccountNeverRefreshes(t *testing.T) {
	h := newHarness(t)
	h.fake.reply(http.MethodGet, "/v1/me", http.StatusOK, member)
	get := func() *pluginv1.WatchSyncGetAccountResponse {
		resp, err := h.server.GetAccount(context.Background(), &pluginv1.WatchSyncGetAccountRequest{Context: h.authCtx(nil)})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := get(); resp.GetAccount().GetDisplayName() != "Florent" || resp.GetAccount().GetProfileUrl() != "https://getrefract.app/u/florent" {
		t.Fatalf("account %v", resp)
	}
	h.fake.on(http.MethodGet, "/v1/me", problemHandler(http.StatusUnauthorized, "INVALID_TOKEN", ""))
	if resp := get(); resp.GetFault().GetCode() != codeInvalidCred {
		t.Fatalf("401: %v", resp)
	}
	if len(h.fake.calls(http.MethodPost, "/api/auth/oauth2/token")) != 0 {
		t.Fatal("GetAccount refreshed the credential")
	}
}

func TestSettings(t *testing.T) {
	cfg, f := readSettings(nil)
	if f != nil || cfg.baseURL != "https://getrefract.app" || cfg.clientID != DefaultClientID {
		t.Fatalf("defaults %v %v", cfg, f)
	}
	cfg, f = readSettings(&pluginv1.WatchSyncProviderConfig{Values: map[string]string{configBaseURL: "https://staging.example.test/", configClientID: "https://x.test/c.json"}})
	if f != nil || cfg.baseURL != "https://staging.example.test" || cfg.clientID != "https://x.test/c.json" {
		t.Fatalf("custom %v %v", cfg, f)
	}
	for _, bad := range []string{"ftp://x", "getrefract.app", "https://user:pw@x.test", "https://x.test/?a=b"} {
		if _, f := readSettings(&pluginv1.WatchSyncProviderConfig{Values: map[string]string{configBaseURL: bad}}); f.GetCode() != codeInvalidReq {
			t.Fatalf("%q accepted", bad)
		}
	}
	if !logRewatches(&pluginv1.WatchSyncAuthenticatedContext{}) || logRewatches(&pluginv1.WatchSyncAuthenticatedContext{ConnectionSettings: map[string]string{"log_rewatches": "false"}}) {
		t.Fatal("log_rewatches default or override")
	}
}

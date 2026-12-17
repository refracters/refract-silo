// Package provider implements Silo's watch_sync_provider.v1 contract on top of
// Refract's public API. It holds no state between calls beyond in-memory
// caches: credentials, cursors and page tokens travel with every request.
package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/refracters/refract-silo/internal/refract"
)

const (
	// DefaultClientID is the client ID metadata document Refract reads to
	// learn about this plugin (OAuth Client ID Metadata Documents).
	DefaultClientID = "https://getrefract.app/developers/clients/silo.json"

	// DeviceScopes are the scopes a device-code connection asks for. Each
	// write scope implies its read scope.
	DeviceScopes = "profile:read library:write history:write ratings:write offline_access"

	// Global config fields, as the host flattens them: "<entry>.<field>".
	configBaseURL  = "server.base_url"
	configClientID = "server.client_id"

	// Connection setting keys.
	settingLogRewatches = "log_rewatches"

	httpTimeout = 30 * time.Second
)

// Options configures a Server. Zero values pick production defaults.
type Options struct {
	HTTPClient *http.Client
	Version    string
	Now        func() time.Time
	Sleep      func(context.Context, time.Duration) error
	// PerMinute and Burst size each credential's request budget.
	PerMinute int
	Burst     int
	// CacheSize bounds the id resolutions kept in memory.
	CacheSize int
}

// Server answers WatchSyncProvider and, through DeviceAuthorization, the
// device-code service. One Server serves every capability of the manifest.
type Server struct {
	pluginv1.UnimplementedWatchSyncProviderServer

	http      *http.Client
	userAgent string
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
	limiters  *refract.LimiterRegistry
	ids       *resolveCache
}

// NewServer builds a Server.
func NewServer(options Options) *Server {
	s := &Server{
		http:  options.HTTPClient,
		now:   options.Now,
		sleep: options.Sleep,
	}
	if s.http == nil {
		s.http = &http.Client{Timeout: httpTimeout}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.sleep == nil {
		s.sleep = refract.SleepContext
	}
	version := strings.TrimSpace(options.Version)
	if version == "" {
		version = "dev"
	}
	s.userAgent = "refract-silo/" + version + " (+https://github.com/refracters/refract-silo)"
	perMinute, burst := options.PerMinute, options.Burst
	if perMinute <= 0 {
		perMinute = refract.DefaultPerMinute
	}
	if burst <= 0 {
		burst = refract.DefaultBurst
	}
	s.limiters = refract.NewLimiterRegistry(256, func() *refract.Limiter {
		return refract.NewLimiter(perMinute, burst, s.now, s.sleep)
	})
	cacheSize := options.CacheSize
	if cacheSize <= 0 {
		cacheSize = 4096
	}
	s.ids = newResolveCache(cacheSize, s.now)
	return s
}

// settings is the plugin's global configuration.
type settings struct {
	baseURL  string
	clientID string
}

// readSettings reads the global config the host sends with each request. An
// empty value falls back to the production default.
func readSettings(config *pluginv1.WatchSyncProviderConfig) (settings, *pluginv1.WatchSyncFault) {
	result := settings{baseURL: refract.DefaultBaseURL, clientID: DefaultClientID}
	values := config.GetValues()
	if raw := strings.TrimSpace(values[configBaseURL]); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.User != nil ||
			(parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return settings{}, fault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
				"The Refract address in the plugin settings must be an http or https address, such as https://getrefract.app.")
		}
		result.baseURL = strings.TrimRight(parsed.String(), "/")
	}
	if raw := strings.TrimSpace(values[configClientID]); raw != "" {
		result.clientID = raw
	}
	return result, nil
}

// logRewatches reads the log_rewatches connection setting, on by default.
func logRewatches(ctx *pluginv1.WatchSyncAuthenticatedContext) bool {
	value, ok := ctx.GetConnectionSettings()[settingLogRewatches]
	if !ok {
		return true
	}
	return strings.TrimSpace(strings.ToLower(value)) != "false"
}

func (s *Server) api(cfg settings, token string) *refract.Client {
	return &refract.Client{
		BaseURL:   cfg.baseURL,
		Token:     token,
		HTTP:      s.http,
		UserAgent: s.userAgent,
		Limiter:   s.limiters.For(limiterKey(cfg.baseURL, token)),
	}
}

func (s *Server) oauth(cfg settings) *refract.OAuthClient {
	return &refract.OAuthClient{BaseURL: cfg.baseURL, HTTP: s.http, UserAgent: s.userAgent}
}

// limiterKey names a credential without keeping it.
func limiterKey(baseURL, token string) string {
	sum := sha256.Sum256([]byte(baseURL + "\x00" + token))
	return hex.EncodeToString(sum[:12])
}

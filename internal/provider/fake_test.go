package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// fakeRefract is a stand-in for Refract's /v1 API and authorization server.
// Tests register a handler per "METHOD /path"; every request is recorded.
type fakeRefract struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	routes   map[string]http.HandlerFunc
	requests []recorded
}

type recorded struct {
	Method  string
	Path    string
	Query   url.Values
	Body    string
	Header  http.Header
	Form    url.Values
	Token   string
	IdemKey string
}

func newFake(t *testing.T) *fakeRefract {
	t.Helper()
	f := &fakeRefract{t: t, routes: map[string]http.HandlerFunc{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeRefract) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recorded{
		Method:  r.Method,
		Path:    r.URL.Path,
		Query:   r.URL.Query(),
		Body:    string(body),
		Header:  r.Header.Clone(),
		Token:   strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
		IdemKey: r.Header.Get("Idempotency-Key"),
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		rec.Form, _ = url.ParseQuery(string(body))
	}
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	handler, ok := f.routes[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if !ok {
		problem(w, http.StatusNotFound, "NOT_FOUND", "")
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	handler(w, r)
}

func (f *fakeRefract) on(method, path string, handler http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[method+" "+path] = handler
}

// reply registers a fixed answer.
func (f *fakeRefract) reply(method, path string, status int, body any) {
	f.on(method, path, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status, body) })
}

func (f *fakeRefract) calls(method, path string) []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recorded
	for _, rec := range f.requests {
		if rec.Method == method && rec.Path == path {
			out = append(out, rec)
		}
	}
	return out
}

func (f *fakeRefract) all() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	if body == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func problem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "https://getrefract.app/developers/errors#" + code, "title": code, "status": status,
		"code": code, "detail": detail, "request_id": "req-1",
	})
}

func problemHandler(status int, code, detail string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { problem(w, status, code, detail) }
}

func oauthError(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, status, map[string]any{"error": code, "error_description": "secret detail that must not leak"})
	}
}

// fakeClock is a clock whose sleeps advance it.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept []time.Duration
}

func newClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.slept = append(c.slept, d)
	return nil
}

func (c *fakeClock) sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.slept...)
}

type harness struct {
	fake     *fakeRefract
	clock    *fakeClock
	server   *Server
	warnings []string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	fake := newFake(t)
	clock := newClock()
	server := NewServer(Options{
		HTTPClient: fake.server.Client(),
		Version:    "test",
		Now:        clock.Now,
		Sleep:      clock.Sleep,
	})
	return &harness{fake: fake, clock: clock, server: server}
}

func (h *harness) config() *pluginv1.WatchSyncProviderConfig {
	return &pluginv1.WatchSyncProviderConfig{Values: map[string]string{configBaseURL: h.fake.server.URL}}
}

func (h *harness) authCtx(settings map[string]string) *pluginv1.WatchSyncAuthenticatedContext {
	return &pluginv1.WatchSyncAuthenticatedContext{
		CapabilityId:       "refract",
		ProviderConfig:     h.config(),
		Credentials:        &pluginv1.WatchSyncCredentials{AccessToken: "access-1", RefreshToken: "refresh-1", TokenType: "Bearer"},
		ConnectionSettings: settings,
	}
}

func (h *harness) apply(t *testing.T, settings map[string]string, events ...*pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyEventsResponse {
	t.Helper()
	resp, err := h.server.ApplyEvents(context.Background(), &pluginv1.WatchSyncApplyEventsRequest{Context: h.authCtx(settings), Events: events})
	if err != nil {
		t.Fatalf("ApplyEvents returned an error: %v", err)
	}
	return resp
}

func (h *harness) list(t *testing.T, kind pluginv1.WatchSyncRemoteStateKind, cursor, pageToken string, pageSize int32) *pluginv1.WatchSyncListRemoteStateResponse {
	t.Helper()
	req := &pluginv1.WatchSyncListRemoteStateRequest{
		Context:   h.authCtx(nil),
		Cursor:    cursor,
		PageToken: pageToken,
		PageSize:  pageSize,
	}
	if kind != pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED {
		req.StateKinds = []pluginv1.WatchSyncRemoteStateKind{kind}
	}
	resp, err := h.server.ListRemoteState(context.Background(), req)
	if err != nil {
		t.Fatalf("ListRemoteState returned an error: %v", err)
	}
	return resp
}

// ── Refract payloads ────────────────────────────────────────────────────────

func work(kind, refractID string, tmdb int64, title string) map[string]any {
	return map[string]any{
		"type": kind, "is_anime": false,
		"ids":   map[string]any{"refract": refractID, "tmdb": tmdb, "imdb": nil, "tvdb": nil},
		"title": title, "original_title": title, "year": 2020,
	}
}

func page(next string, items ...any) map[string]any {
	if items == nil {
		items = []any{}
	}
	body := map[string]any{"data": items, "next_cursor": nil, "has_more": false}
	if next != "" {
		body["next_cursor"] = next
		body["has_more"] = true
	}
	return body
}

func searchHit(kind, refractID string) map[string]any {
	return map[string]any{"data": []any{work(kind, refractID, 1, "x")}}
}

func episodeHit(showID string, season, number int) map[string]any {
	return map[string]any{"data": []any{map[string]any{
		"type": "episode", "ids": map[string]any{"refract": nil},
		"show":    work("show", showID, 1, "Show"),
		"episode": map[string]any{"season": season, "number": number},
	}}}
}

// ── Silo events ─────────────────────────────────────────────────────────────

func movieMedia(tmdb string) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{MediaType: mediaMovie, Title: "A movie", ExternalIds: map[string]string{"tmdb": tmdb}}
}

func seriesMedia(tmdb string) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{MediaType: mediaSeries, Title: "A show", ExternalIds: map[string]string{"tmdb": tmdb}}
}

func episodeMediaOf(seriesTMDB string, season, number int32) *pluginv1.WatchSyncMedia {
	return &pluginv1.WatchSyncMedia{
		MediaType:         mediaEpisode,
		ExternalIds:       map[string]string{},
		SeriesExternalIds: map[string]string{"tmdb": seriesTMDB},
		SeasonNumber:      season,
		EpisodeNumber:     number,
	}
}

func event(id string, op pluginv1.WatchSyncOperation, media *pluginv1.WatchSyncMedia) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{EventId: id, Operation: op, Media: media}
}

func resultOf(t *testing.T, resp *pluginv1.WatchSyncApplyEventsResponse, id string) *pluginv1.WatchSyncApplyResult {
	t.Helper()
	if resp.GetFault() != nil {
		t.Fatalf("unexpected batch fault: %v", resp.GetFault())
	}
	for _, result := range resp.GetResults() {
		if result.GetEventId() == id {
			return result
		}
	}
	t.Fatalf("no result for event %q in %v", id, resp.GetResults())
	return nil
}

func expectStatus(t *testing.T, resp *pluginv1.WatchSyncApplyEventsResponse, id string, status pluginv1.WatchSyncApplyStatus) *pluginv1.WatchSyncApplyResult {
	t.Helper()
	result := resultOf(t, resp, id)
	if result.GetStatus() != status {
		t.Fatalf("event %q: status %v, want %v (fault %v)", id, result.GetStatus(), status, result.GetFault())
	}
	return result
}

func decodeBody(t *testing.T, rec recorded) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(rec.Body), &body); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body, err)
	}
	return body
}

package provider

import (
	"net/http"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	opWatched     = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED
	opUnwatched   = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED
	opAddFav      = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_FAVORITE
	opRemoveFav   = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FAVORITE
	opAddList     = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST
	opRemoveList  = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST
	opSetRating   = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING
	opRemoveRate  = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING
	opDrop        = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_DROPPED
	opUndrop      = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_UNMARK_DROPPED
	opScrobStart  = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START
	opScrobPause  = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE
	opScrobStop   = pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP
	originPlayEnd = pluginv1.WatchSyncOrigin_WATCH_SYNC_ORIGIN_PLAYBACK_COMPLETION
)

// searches registers the external-id lookups the tests use: movie tmdb 603 is
// m1, show tmdb 1399 is s1, and its S01E02 resolves in TMDB numbering.
func (h *harness) searches() {
	h.fake.on(http.MethodGet, "/v1/search/tmdb/603", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, searchHit("movie", "m1"))
	})
	h.fake.on(http.MethodGet, "/v1/search/tmdb/1399", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("type") {
		case "show":
			writeJSON(w, http.StatusOK, searchHit("show", "s1"))
		case "episode":
			if q.Get("numbering") == "tmdb" && q.Get("season") != "" {
				writeJSON(w, http.StatusOK, episodeHit("s1", atoi(q.Get("season")), atoi(q.Get("number"))))
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
		}
	})
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}

func TestMovieWatchIsLoggedOnceUnderRedelivery(t *testing.T) {
	h := newHarness(t)
	h.searches()
	first := true
	h.fake.on(http.MethodPost, "/v1/history/movies", func(w http.ResponseWriter, _ *http.Request) {
		if first {
			first = false
			writeJSON(w, http.StatusCreated, map[string]any{"result": "watched"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": "duplicate"})
	})
	ev := event("hist-1", opWatched, movieMedia("603"))
	ev.OccurredAt = timestamppb.New(time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC))
	expectStatus(t, h.apply(t, nil, ev), "hist-1", statusApplied)
	expectStatus(t, h.apply(t, nil, ev), "hist-1", statusNoChange)
	calls := h.fake.calls(http.MethodPost, "/v1/history/movies")
	if len(calls) != 2 || calls[0].IdemKey == "" || calls[0].IdemKey != calls[1].IdemKey || !strings.HasPrefix(calls[0].IdemKey, "silo-") {
		t.Fatalf("idempotency keys %q / %q", calls[0].IdemKey, calls[1].IdemKey)
	}
	body := decodeBody(t, calls[0])
	if body["movie_id"] != "m1" || body["watched_at"] != "2026-12-01T20:00:00Z" {
		t.Fatalf("body %v", body)
	}
	if calls[0].Token != "access-1" {
		t.Fatalf("token %q", calls[0].Token)
	}
	// The search answer is cached: one lookup for two deliveries.
	if n := len(h.fake.calls(http.MethodGet, "/v1/search/tmdb/603")); n != 1 {
		t.Fatalf("%d searches", n)
	}
}

func TestMovieRewatchSkippedWhenRewatchLoggingIsOff(t *testing.T) {
	h := newHarness(t)
	h.searches()
	item := work("movie", "m1", 603, "A movie")
	item["status"] = "completed"
	h.fake.reply(http.MethodGet, "/v1/library/m1", http.StatusOK, item)
	resp := h.apply(t, map[string]string{"log_rewatches": "false"}, event("e1", opWatched, movieMedia("603")))
	expectStatus(t, resp, "e1", statusNoChange)
	if len(h.fake.calls(http.MethodPost, "/v1/history/movies")) != 0 {
		t.Fatal("a rewatch was logged with log_rewatches off")
	}
}

func TestEpisodeWatchThenRewatch(t *testing.T) {
	h := newHarness(t)
	h.searches()
	status := http.StatusCreated
	h.fake.on(http.MethodPut, "/v1/history/episodes/s1/1/2", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, status, map[string]any{})
	})
	h.fake.reply(http.MethodPost, "/v1/history/rewatches", http.StatusCreated, map[string]any{"result": "rewatched"})
	expectStatus(t, h.apply(t, nil, event("e1", opWatched, episodeMediaOf("1399", 1, 2))), "e1", statusApplied)
	if n := len(h.fake.calls(http.MethodPost, "/v1/history/rewatches")); n != 0 {
		t.Fatalf("first watch logged %d rewatches", n)
	}
	status = http.StatusOK
	expectStatus(t, h.apply(t, nil, event("e2", opWatched, episodeMediaOf("1399", 1, 2))), "e2", statusApplied)
	rewatch := h.fake.calls(http.MethodPost, "/v1/history/rewatches")
	if len(rewatch) != 1 || rewatch[0].IdemKey == "" {
		t.Fatalf("rewatch calls %v", rewatch)
	}
	body := decodeBody(t, rewatch[0])
	if body["show_id"] != "s1" || body["season"] != float64(1) || body["number"] != float64(2) {
		t.Fatalf("rewatch body %v", body)
	}
	expectStatus(t, h.apply(t, map[string]string{"log_rewatches": "false"}, event("e3", opWatched, episodeMediaOf("1399", 1, 2))), "e3", statusNoChange)
	if n := len(h.fake.calls(http.MethodPost, "/v1/history/rewatches")); n != 1 {
		t.Fatalf("rewatch logged with the setting off (%d calls)", n)
	}
	// The episode's own ids were tried before its show's.
	searches := h.fake.calls(http.MethodGet, "/v1/search/tmdb/1399")
	if len(searches) == 0 || searches[0].Query.Get("numbering") != "tmdb" || searches[0].Query.Get("season") != "1" {
		t.Fatalf("searches %v", searches)
	}
}

func TestEpisodeResolutionFallsBackToTheTVDBAndAbsoluteNumbers(t *testing.T) {
	h := newHarness(t)
	h.fake.on(http.MethodGet, "/v1/search/tvdb/81189", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("numbering") == "absolute" && q.Get("number") == "62" {
			writeJSON(w, http.StatusOK, episodeHit("s9", 5, 16))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
	})
	h.fake.reply(http.MethodPut, "/v1/history/episodes/s9/5/16", http.StatusCreated, map[string]any{})
	media := &pluginv1.WatchSyncMedia{
		MediaType:             mediaEpisode,
		SeriesExternalIds:     map[string]string{"tvdb": "81189"},
		SeasonNumber:          5,
		EpisodeNumber:         99,
		AbsoluteEpisodeNumber: 62,
	}
	expectStatus(t, h.apply(t, nil, event("e1", opWatched, media)), "e1", statusApplied)
	calls := h.fake.calls(http.MethodGet, "/v1/search/tvdb/81189")
	if len(calls) != 2 || calls[0].Query.Get("numbering") != "tvdb" || calls[1].Query.Get("numbering") != "absolute" {
		t.Fatalf("searches %v", calls)
	}
}

func TestProviderItemKeySkipsTheSearch(t *testing.T) {
	h := newHarness(t)
	h.fake.reply(http.MethodPut, "/v1/history/episodes/s7/2/3", http.StatusCreated, map[string]any{})
	ev := event("e1", opWatched, episodeMediaOf("1399", 9, 9))
	ev.ProviderItemKey = "episode:s7:2:3"
	expectStatus(t, h.apply(t, nil, ev), "e1", statusApplied)
	for _, call := range h.fake.all() {
		if strings.HasPrefix(call.Path, "/v1/search/") {
			t.Fatalf("searched %s", call.Path)
		}
	}
}

func TestStaleProviderKeyIsResolvedAgain(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.on(http.MethodPut, "/v1/watchlist/gone", problemHandler(http.StatusNotFound, "NOT_FOUND", ""))
	h.fake.reply(http.MethodPut, "/v1/watchlist/m1", http.StatusCreated, map[string]any{})
	ev := event("e1", opAddList, movieMedia("603"))
	ev.ProviderItemKey = "movie:gone"
	expectStatus(t, h.apply(t, nil, ev), "e1", statusApplied)
}

func TestUnmatchedAndUnusableEventsAreRejected(t *testing.T) {
	h := newHarness(t)
	h.fake.reply(http.MethodGet, "/v1/search/tmdb/42", http.StatusOK, map[string]any{"data": []any{}})
	resp := h.apply(t, nil,
		event("nomatch", opAddList, movieMedia("42")),
		event("noids", opAddList, &pluginv1.WatchSyncMedia{MediaType: mediaMovie}),
		event("badid", opAddList, &pluginv1.WatchSyncMedia{MediaType: mediaMovie, ExternalIds: map[string]string{"tmdb": "../x"}}),
		event("episode-fav", opAddFav, episodeMediaOf("1399", 1, 1)),
	)
	if r := expectStatus(t, resp, "nomatch", statusRejected); r.GetFault().GetCode() != codePermanent {
		t.Fatalf("nomatch fault %v", r.GetFault())
	}
	for _, id := range []string{"noids", "badid", "episode-fav"} {
		if r := expectStatus(t, resp, id, statusRejected); r.GetFault().GetCode() != codeInvalidReq {
			t.Fatalf("%s fault %v", id, r.GetFault())
		}
	}
}

func TestMarkUnwatched(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodDelete, "/v1/history/episodes/s1/1/2", http.StatusNoContent, nil)
	h.fake.on(http.MethodGet, "/v1/history/movies", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			writeJSON(w, http.StatusOK, page("c2",
				map[string]any{"id": "p1", "kind": "first_watch", "movie": work("movie", "m1", 603, "A"), "watched_at": nil},
				map[string]any{"id": "px", "kind": "first_watch", "movie": work("movie", "other", 1, "B"), "watched_at": nil},
			))
			return
		}
		writeJSON(w, http.StatusOK, page("", map[string]any{"id": "p2", "kind": "rewatch", "movie": work("movie", "m1", 603, "A"), "watched_at": nil}))
	})
	var deleted []string
	for _, id := range []string{"p1", "p2"} {
		id := id
		h.fake.on(http.MethodDelete, "/v1/history/movies/"+id, func(w http.ResponseWriter, _ *http.Request) {
			deleted = append(deleted, id)
			w.WriteHeader(http.StatusNoContent)
		})
	}
	resp := h.apply(t, nil, event("ep", opUnwatched, episodeMediaOf("1399", 1, 2)), event("mv", opUnwatched, movieMedia("603")))
	expectStatus(t, resp, "ep", statusApplied)
	expectStatus(t, resp, "mv", statusApplied)
	if strings.Join(deleted, ",") != "p2,p1" {
		t.Fatalf("deleted %v, want the rewatch first", deleted)
	}
}

func TestFavorites(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodPut, "/v1/favorites/m1", http.StatusCreated, work("movie", "m1", 603, "A"))
	h.fake.reply(http.MethodPut, "/v1/favorites/s1", http.StatusOK, work("show", "s1", 1399, "S"))
	h.fake.reply(http.MethodDelete, "/v1/favorites/m1", http.StatusNoContent, nil)
	resp := h.apply(t, nil,
		event("add-movie", opAddFav, movieMedia("603")),
		event("add-show", opAddFav, seriesMedia("1399")),
		event("remove", opRemoveFav, movieMedia("603")),
	)
	expectStatus(t, resp, "add-movie", statusApplied)
	expectStatus(t, resp, "add-show", statusNoChange)
	expectStatus(t, resp, "remove", statusApplied)

	h.fake.on(http.MethodPut, "/v1/favorites/m1", problemHandler(http.StatusUnprocessableEntity, "FAVORITES_CAP", ""))
	r := expectStatus(t, h.apply(t, nil, event("cap", opAddFav, movieMedia("603"))), "cap", statusRejected)
	if r.GetFault().GetCode() != codePermanent || !strings.Contains(r.GetFault().GetSafeMessage(), "full") {
		t.Fatalf("cap fault %v", r.GetFault())
	}
}

func TestWatchlist(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodPut, "/v1/watchlist/m1", http.StatusCreated, map[string]any{})
	h.fake.on(http.MethodPut, "/v1/watchlist/s1", problemHandler(http.StatusConflict, "IN_LIBRARY", "completed"))
	resp := h.apply(t, nil, event("add", opAddList, movieMedia("603")), event("in-lib", opAddList, seriesMedia("1399")))
	expectStatus(t, resp, "add", statusApplied)
	if r := expectStatus(t, resp, "in-lib", statusRejected); !strings.Contains(r.GetFault().GetSafeMessage(), "completed") {
		t.Fatalf("in-library fault %v", r.GetFault())
	}

	h.fake.reply(http.MethodDelete, "/v1/watchlist/m1", http.StatusNoContent, nil)
	h.fake.on(http.MethodDelete, "/v1/watchlist/s1", problemHandler(http.StatusConflict, "IN_LIBRARY", "in_progress"))
	resp = h.apply(t, nil, event("rm", opRemoveList, movieMedia("603")), event("rm-tracked", opRemoveList, seriesMedia("1399")))
	expectStatus(t, resp, "rm", statusApplied)
	expectStatus(t, resp, "rm-tracked", statusNoChange)

	h.fake.on(http.MethodDelete, "/v1/watchlist/s1", problemHandler(http.StatusConflict, "IN_LIBRARY", "has_rating_review_or_history"))
	expectStatus(t, h.apply(t, nil, event("rm-kept", opRemoveList, seriesMedia("1399"))), "rm-kept", statusRejected)
}

func TestRatings(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodPut, "/v1/ratings/movies/m1", http.StatusOK, map[string]any{})
	h.fake.reply(http.MethodPut, "/v1/ratings/episodes/s1/1/2", http.StatusCreated, map[string]any{})
	h.fake.reply(http.MethodDelete, "/v1/ratings/shows/s1", http.StatusNoContent, nil)
	rate := func(id string, media *pluginv1.WatchSyncMedia, value int32) *pluginv1.WatchSyncEvent {
		ev := event(id, opSetRating, media)
		ev.Rating = value
		return ev
	}
	resp := h.apply(t, nil,
		rate("movie", movieMedia("603"), 8),
		rate("episode", episodeMediaOf("1399", 1, 2), 10),
		rate("zero", movieMedia("603"), 0),
		rate("eleven", movieMedia("603"), 11),
		event("unrate", opRemoveRate, seriesMedia("1399")),
	)
	expectStatus(t, resp, "movie", statusApplied)
	expectStatus(t, resp, "episode", statusApplied)
	expectStatus(t, resp, "zero", statusRejected)
	expectStatus(t, resp, "eleven", statusRejected)
	expectStatus(t, resp, "unrate", statusApplied)
	if body := decodeBody(t, h.fake.calls(http.MethodPut, "/v1/ratings/movies/m1")[0]); body["value"] != float64(8) {
		t.Fatalf("rating body %v", body)
	}
}

func TestDropped(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodPut, "/v1/library/s1", http.StatusOK, map[string]any{})
	item := work("show", "s1", 1399, "S")
	item["status"] = "dropped"
	item["progress"] = map[string]any{"watched_episodes": 4}
	h.fake.reply(http.MethodGet, "/v1/library/s1", http.StatusOK, item)
	resp := h.apply(t, nil, event("drop", opDrop, seriesMedia("1399")), event("undrop", opUndrop, seriesMedia("1399")), event("movie", opDrop, movieMedia("603")))
	expectStatus(t, resp, "drop", statusApplied)
	expectStatus(t, resp, "undrop", statusApplied)
	expectStatus(t, resp, "movie", statusRejected)
	puts := h.fake.calls(http.MethodPut, "/v1/library/s1")
	if decodeBody(t, puts[0])["status"] != "dropped" || decodeBody(t, puts[1])["status"] != "in_progress" {
		t.Fatalf("library writes %v / %v", puts[0].Body, puts[1].Body)
	}
	item["status"] = "in_progress"
	expectStatus(t, h.apply(t, nil, event("undrop-again", opUndrop, seriesMedia("1399"))), "undrop-again", statusNoChange)
}

func TestScrobbling(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodPut, "/v1/progress/movies/m1", http.StatusOK, map[string]any{})
	h.fake.reply(http.MethodPut, "/v1/progress/episodes/s1/1/2", http.StatusNoContent, nil)
	h.fake.reply(http.MethodDelete, "/v1/progress/movies/m1", http.StatusNoContent, nil)
	h.fake.reply(http.MethodPost, "/v1/history/movies", http.StatusCreated, map[string]any{"result": "watched"})
	scrobble := func(id string, op pluginv1.WatchSyncOperation, media *pluginv1.WatchSyncMedia, position, duration float64) *pluginv1.WatchSyncEvent {
		ev := event(id, op, media)
		ev.PositionSeconds, ev.DurationSeconds, ev.PlaybackSessionId = position, duration, "session-1"
		return ev
	}
	stop := scrobble("stop", opScrobStop, movieMedia("603"), 7200, 7200)
	stop.Completed = true
	stop.WatchHistoryId = "history-9"
	resp := h.apply(t, nil,
		scrobble("start", opScrobStart, movieMedia("603"), 0, 7200.4),
		scrobble("pause", opScrobPause, episodeMediaOf("1399", 1, 2), 2700, 2800),
		scrobble("no-duration", opScrobPause, movieMedia("603"), 30, 0),
		stop,
	)
	expectStatus(t, resp, "start", statusApplied)
	expectStatus(t, resp, "pause", statusApplied)
	expectStatus(t, resp, "no-duration", statusNoChange)
	expectStatus(t, resp, "stop", statusApplied)
	body := decodeBody(t, h.fake.calls(http.MethodPut, "/v1/progress/movies/m1")[0])
	if body["state"] != "playing" || body["position_seconds"] != float64(0) || body["duration_seconds"] != 7200.4 {
		t.Fatalf("progress body %v", body)
	}
	if body := decodeBody(t, h.fake.calls(http.MethodPut, "/v1/progress/episodes/s1/1/2")[0]); body["state"] != "paused" {
		t.Fatalf("episode progress body %v", body)
	}
	if n := len(h.fake.calls(http.MethodDelete, "/v1/progress/movies/m1")); n != 1 {
		t.Fatalf("progress cleared %d times", n)
	}
	// The completed stop and the later export of the same play share their
	// Idempotency-Key, so Refract logs the play once.
	export := event("history-9", opWatched, movieMedia("603"))
	export.WatchHistoryId = "history-9"
	h.apply(t, nil, export)
	plays := h.fake.calls(http.MethodPost, "/v1/history/movies")
	if len(plays) != 2 || plays[0].IdemKey != plays[1].IdemKey {
		t.Fatalf("play keys %v", plays)
	}
}

func TestPlaybackCompletionClearsTheResumePoint(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodPut, "/v1/history/episodes/s1/1/2", http.StatusCreated, map[string]any{})
	h.fake.reply(http.MethodDelete, "/v1/progress/episodes/s1/1/2", http.StatusNoContent, nil)
	ev := event("e1", opWatched, episodeMediaOf("1399", 1, 2))
	ev.Origin = originPlayEnd
	expectStatus(t, h.apply(t, nil, ev), "e1", statusApplied)
	if n := len(h.fake.calls(http.MethodDelete, "/v1/progress/episodes/s1/1/2")); n != 1 {
		t.Fatalf("progress cleared %d times", n)
	}
}

// ── Faults ──────────────────────────────────────────────────────────────────

func TestExpiredTokenIsRefreshedAndReturned(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.on(http.MethodPut, "/v1/watchlist/m1", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-2" {
			problem(w, http.StatusUnauthorized, "INVALID_TOKEN", "")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{})
	})
	h.fake.reply(http.MethodPost, "/api/auth/oauth2/token", http.StatusOK, map[string]any{"access_token": "access-2", "refresh_token": "refresh-2", "expires_in": 3600})
	resp := h.apply(t, nil, event("e1", opAddList, movieMedia("603")))
	expectStatus(t, resp, "e1", statusApplied)
	if resp.GetUpdatedCredentials().GetAccessToken() != "access-2" || resp.GetUpdatedCredentials().GetRefreshToken() != "refresh-2" {
		t.Fatalf("updated credentials %v", resp.GetUpdatedCredentials())
	}
}

func TestRejectedCredentialFailsTheBatch(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.on(http.MethodPut, "/v1/watchlist/m1", problemHandler(http.StatusUnauthorized, "INVALID_TOKEN", ""))
	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadRequest, "invalid_grant"))
	resp := h.apply(t, nil, event("e1", opAddList, movieMedia("603")))
	if resp.GetFault().GetCode() != codeInvalidCred || len(resp.GetResults()) != 0 {
		t.Fatalf("response %v", resp)
	}

	h.fake.on(http.MethodPut, "/v1/watchlist/m1", problemHandler(http.StatusForbidden, "INSUFFICIENT_SCOPE", ""))
	if resp := h.apply(t, nil, event("e1", opAddList, movieMedia("603"))); resp.GetFault().GetCode() != codePermission {
		t.Fatalf("403 response %v", resp)
	}
}

func TestRateLimits(t *testing.T) {
	h := newHarness(t)
	h.searches()
	calls := 0
	h.fake.on(http.MethodPut, "/v1/watchlist/m1", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "3")
			problem(w, http.StatusTooManyRequests, "RATE_LIMITED", "")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{})
	})
	expectStatus(t, h.apply(t, nil, event("short", opAddList, movieMedia("603"))), "short", statusApplied)
	if sleeps := h.clock.sleeps(); len(sleeps) == 0 || sleeps[0] != 3*time.Second {
		t.Fatalf("sleeps %v", sleeps)
	}

	h.fake.on(http.MethodPut, "/v1/watchlist/m1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusTooManyRequests, "RATE_LIMITED", "")
	})
	resp := h.apply(t, nil, event("long", opAddList, movieMedia("603")), event("next", opAddList, seriesMedia("1399")))
	for _, id := range []string{"long", "next"} {
		r := expectStatus(t, resp, id, statusRetry)
		if r.GetFault().GetCode() != codeRateLimited || r.GetFault().GetRetryAfter().AsDuration() != time.Minute {
			t.Fatalf("%s fault %v", id, r.GetFault())
		}
	}
	if n := len(h.fake.calls(http.MethodPut, "/v1/watchlist/s1")); n != 0 {
		t.Fatalf("kept sending after a long 429 (%d)", n)
	}
}

func TestServerErrorsAreRetried(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.on(http.MethodPut, "/v1/watchlist/m1", problemHandler(http.StatusServiceUnavailable, "UNAVAILABLE", ""))
	h.fake.reply(http.MethodPut, "/v1/watchlist/s1", http.StatusCreated, map[string]any{})
	resp := h.apply(t, nil, event("down", opAddList, movieMedia("603")), event("up", opAddList, seriesMedia("1399")))
	if r := expectStatus(t, resp, "down", statusRetry); r.GetFault().GetCode() != codeTemporary {
		t.Fatalf("fault %v", r.GetFault())
	}
	expectStatus(t, resp, "up", statusApplied)
	h.fake.on(http.MethodGet, "/v1/search/tmdb/7", problemHandler(http.StatusServiceUnavailable, "UNAVAILABLE", ""))
	expectStatus(t, h.apply(t, nil, event("search-down", opAddList, movieMedia("7"))), "search-down", statusRetry)
	// An unavailable search is not cached as "no match".
	h.fake.reply(http.MethodGet, "/v1/search/tmdb/7", http.StatusOK, searchHit("movie", "m7"))
	h.fake.reply(http.MethodPut, "/v1/watchlist/m7", http.StatusCreated, map[string]any{})
	expectStatus(t, h.apply(t, nil, event("search-up", opAddList, movieMedia("7"))), "search-up", statusApplied)
}

func TestDuplicateEventIDsAreAnsweredOnce(t *testing.T) {
	h := newHarness(t)
	h.searches()
	h.fake.reply(http.MethodPut, "/v1/watchlist/m1", http.StatusCreated, map[string]any{})
	resp := h.apply(t, nil, event("same", opAddList, movieMedia("603")), event("same", opAddList, movieMedia("603")))
	if len(resp.GetResults()) != 1 || len(h.fake.calls(http.MethodPut, "/v1/watchlist/m1")) != 1 {
		t.Fatalf("results %v", resp.GetResults())
	}
}

func TestResolveCacheIsBounded(t *testing.T) {
	clock := newClock()
	cache := newResolveCache(2, clock.Now)
	cache.put("a", resolved{id: "1"}, true)
	cache.put("b", resolved{id: "2"}, true)
	cache.get("a")
	cache.put("c", resolved{id: "3"}, false)
	if _, ok := cache.get("b"); ok || cache.len() != 2 {
		t.Fatal("the least recently used entry was kept")
	}
	_ = clock.Sleep(t.Context(), unresolvedTTL)
	if _, ok := cache.get("c"); ok {
		t.Fatal("an expired miss was served")
	}
	if _, ok := cache.get("a"); !ok {
		t.Fatal("a fresh hit expired")
	}
}

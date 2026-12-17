package provider

import (
	"net/http"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func episodeWatch(showID string, tmdb int64, season, number, rewatches int, day string) map[string]any {
	return map[string]any{
		"show": work("show", showID, tmdb, "Show "+showID), "episode": map[string]any{"season": season, "number": number},
		"episode_tmdb_id": 9000 + number, "watched_at": map[string]any{"local": day, "tz": "Europe/Paris"},
		"rewatch_count": rewatches, "is_special": false, "runtime_minutes": 50,
	}
}

func moviePlay(id, movieID string, tmdb int64, kind, day string) map[string]any {
	return map[string]any{"id": id, "movie": work("movie", movieID, tmdb, "Movie "+movieID), "kind": kind,
		"watched_at": map[string]any{"local": day, "tz": nil}}
}

// traverse follows a traversal to its last page the way Silo does, checking
// the paging contract on every page.
func (h *harness) traverse(t *testing.T, kind pluginv1.WatchSyncRemoteStateKind, cursor string, pageSize int32) ([]*pluginv1.WatchSyncRemoteState, *pluginv1.WatchSyncListRemoteStateResponse, int) {
	t.Helper()
	var items []*pluginv1.WatchSyncRemoteState
	token := ""
	seen := map[string]bool{}
	pages := 0
	var first *pluginv1.WatchSyncListRemoteStateResponse
	for {
		resp := h.list(t, kind, cursor, token, pageSize)
		pages++
		if resp.GetFault() != nil {
			t.Fatalf("page %d fault %v", pages, resp.GetFault())
		}
		if first == nil {
			first = resp
		} else if resp.GetCompleteSnapshot() != first.GetCompleteSnapshot() {
			t.Fatalf("complete_snapshot changed on page %d", pages)
		}
		if len(resp.GetItems()) > int(pageSize) && pageSize > 0 {
			t.Fatalf("page %d has %d items for page_size %d", pages, len(resp.GetItems()), pageSize)
		}
		items = append(items, resp.GetItems()...)
		h.warnings = append(h.warnings, resp.GetWarnings()...)
		if resp.GetNextPageToken() == "" {
			resp.CompleteSnapshot = first.GetCompleteSnapshot()
			return items, resp, pages
		}
		if resp.GetNextCursor() != "" {
			t.Fatalf("page %d returned a cursor before the last page", pages)
		}
		if seen[resp.GetNextPageToken()] {
			t.Fatalf("page token repeated on page %d", pages)
		}
		seen[resp.GetNextPageToken()] = true
		token = resp.GetNextPageToken()
		if pages > 50 {
			t.Fatal("traversal does not end")
		}
	}
}

func TestWatchedFullSnapshotThenChangeFeed(t *testing.T) {
	h := newHarness(t)
	h.fake.reply(http.MethodGet, "/v1/changes/head", http.StatusOK, map[string]any{"cursor": "head-1"})
	h.fake.on(http.MethodGet, "/v1/history/episodes", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != "2" {
			t.Errorf("limit %q", r.URL.Query().Get("limit"))
		}
		if r.URL.Query().Get("cursor") == "" {
			writeJSON(w, http.StatusOK, page("e2",
				episodeWatch("s1", 1399, 1, 1, 0, "2026-01-02T21:00:00.000000+01:00"),
				episodeWatch("s1", 1399, 1, 2, 2, "2026-01-03")))
			return
		}
		writeJSON(w, http.StatusOK, page("", episodeWatch("s2", 0, 1, 1, 0, "2026-01-04")))
	})
	h.fake.reply(http.MethodGet, "/v1/history/movies", http.StatusOK, page("",
		moviePlay("p1", "m1", 603, "first_watch", "2025-05-01"),
		moviePlay("p2", "m1", 603, "rewatch", "2026-02-01")))
	h.fake.reply(http.MethodGet, "/v1/history/rewatches", http.StatusOK, page("",
		map[string]any{"id": "r1", "show": work("show", "s1", 1399, "S"), "scope": "season", "season": 1, "episode": nil, "watched_at": nil}))

	items, last, pages := h.traverse(t, kindWatched, "", 2)
	if !last.GetCompleteSnapshot() || last.GetNextCursor() != "rf1.head-1" {
		t.Fatalf("last page complete=%v cursor=%q", last.GetCompleteSnapshot(), last.GetNextCursor())
	}
	if pages < 3 {
		t.Fatalf("%d pages", pages)
	}
	// s2 has no external id: skipped with a warning.
	if len(items) != 3 || !strings.Contains(strings.Join(h.warnings, " "), "Skipped 1") {
		t.Fatalf("items %v", items)
	}
	byKey := map[string]*pluginv1.WatchSyncRemoteState{}
	for _, item := range items {
		byKey[item.GetProviderItemKey()] = item
	}
	ep := byKey["episode:s1:1:2"]
	if ep.GetWatched().GetPlayCount() != 3 || ep.GetMedia().GetSeriesExternalIds()["tmdb"] != "1399" || ep.GetMedia().GetExternalIds()["tmdb"] != "9002" ||
		ep.GetMedia().GetSeasonNumber() != 1 || ep.GetMedia().GetEpisodeNumber() != 2 {
		t.Fatalf("episode %v", ep)
	}
	if got := byKey["episode:s1:1:1"].GetWatched().GetLastWatchedAt().AsTime().UTC().Format("2006-01-02T15:04"); got != "2026-01-02T20:00" {
		t.Fatalf("local time not read with its offset: %s", got)
	}
	movie := byKey["movie:m1"]
	if movie.GetWatched().GetPlayCount() != 2 || movie.GetWatched().GetLastWatchedAt().AsTime().Format("2006-01-02") != "2026-02-01" {
		t.Fatalf("movie %v", movie)
	}
	if head := h.fake.all()[0]; head.Path != "/v1/changes/head" {
		t.Fatalf("first request %s, want the feed head", head.Path)
	}

	// Next sync: the change feed from the stored cursor.
	h.fake.on(http.MethodGet, "/v1/changes", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cursor") {
		case "head-1":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"type": "episode_watch", "action": "upsert", "changed_at": "2026-12-17T10:00:00Z",
					"show": map[string]any{"refract": "s1"}, "episode": map[string]any{"season": 1, "number": 3},
					"item": episodeWatch("s1", 1399, 1, 3, 0, "2026-12-16")},
				map[string]any{"type": "episode_watch", "action": "delete", "changed_at": "2026-12-17T10:01:00Z",
					"show": map[string]any{"refract": "s1"}, "episode": map[string]any{"season": 1, "number": 1}, "item": nil},
				map[string]any{"type": "library_item", "action": "upsert", "changed_at": "2026-12-17T10:02:00Z",
					"ids": map[string]any{"refract": "s1"}, "item": work("show", "s1", 1399, "S")},
			}, "next_cursor": "c-2", "has_more": true})
		case "c-2":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"type": "movie_play", "action": "upsert", "changed_at": "2026-12-17T11:00:00Z", "play_id": "p3",
					"movie": map[string]any{"refract": "m1"}, "item": moviePlay("p3", "m1", 603, "rewatch", "2026-12-17")},
			}, "next_cursor": "c-3", "has_more": false})
		default:
			problem(w, http.StatusBadRequest, "INVALID_CURSOR", "")
		}
	})
	items, last, _ = h.traverse(t, kindWatched, "rf1.head-1", 2)
	if last.GetCompleteSnapshot() || last.GetNextCursor() != "rf1.c-3" || len(items) != 2 {
		t.Fatalf("delta complete=%v cursor=%q items=%v", last.GetCompleteSnapshot(), last.GetNextCursor(), items)
	}
	if items[0].GetProviderItemKey() != "episode:s1:1:3" || items[1].GetProviderItemKey() != "movie:m1" {
		t.Fatalf("delta items %v", items)
	}
}

func TestSyncResetRestartsWithAFullSnapshot(t *testing.T) {
	h := newHarness(t)
	h.fake.on(http.MethodGet, "/v1/changes", problemHandler(http.StatusGone, "SYNC_RESET_REQUIRED", ""))
	h.fake.reply(http.MethodGet, "/v1/changes/head", http.StatusOK, map[string]any{"cursor": "head-9"})
	h.fake.reply(http.MethodGet, "/v1/history/episodes", http.StatusOK, page("", episodeWatch("s1", 1399, 1, 1, 0, "2026-01-02")))
	h.fake.reply(http.MethodGet, "/v1/history/movies", http.StatusOK, page(""))
	h.fake.reply(http.MethodGet, "/v1/history/rewatches", http.StatusOK, page(""))
	items, last, _ := h.traverse(t, kindWatched, "rf1.old", 50)
	if !last.GetCompleteSnapshot() || last.GetNextCursor() != "rf1.head-9" || len(items) != 1 {
		t.Fatalf("reset traversal complete=%v cursor=%q items=%d", last.GetCompleteSnapshot(), last.GetNextCursor(), len(items))
	}
	// A cursor this plugin did not write also starts over.
	if resp := h.list(t, kindWatched, "something-else", "", 50); !resp.GetCompleteSnapshot() {
		t.Fatal("foreign cursor did not start a full read")
	}
}

func TestResetInTheMiddleOfAFeedTraversalFails(t *testing.T) {
	h := newHarness(t)
	h.fake.on(http.MethodGet, "/v1/changes", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "a" {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"type": "movie_play", "action": "upsert", "changed_at": "2026-12-17T11:00:00Z", "play_id": "p3",
					"movie": map[string]any{"refract": "m1"}, "item": moviePlay("p3", "m1", 603, "rewatch", "2026-12-17")},
			}, "next_cursor": "b", "has_more": true})
			return
		}
		problem(w, http.StatusGone, "SYNC_RESET_REQUIRED", "")
	})
	first := h.list(t, kindWatched, "rf1.a", "", 50)
	if first.GetNextPageToken() == "" || first.GetCompleteSnapshot() {
		t.Fatalf("first page %v", first)
	}
	second := h.list(t, kindWatched, "rf1.a", first.GetNextPageToken(), 50)
	if second.GetFault().GetCode() != codeTemporary {
		t.Fatalf("second page %v", second)
	}
}

func TestRatingsFullAndTombstones(t *testing.T) {
	h := newHarness(t)
	h.fake.reply(http.MethodGet, "/v1/changes/head", http.StatusOK, map[string]any{"cursor": "h"})
	h.fake.on(http.MethodGet, "/v1/ratings", func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		w0 := work(target, target[:1]+"1", 10, "T")
		writeJSON(w, http.StatusOK, page("", map[string]any{"target": target, "value": 7, "work": w0, "episode": nil,
			"rated_at": "2026-01-01T00:00:00Z", "updated_at": "2026-02-01T00:00:00Z"}))
	})
	items, last, _ := h.traverse(t, kindRating, "", 50)
	if !last.GetCompleteSnapshot() || len(items) != 2 || items[0].GetRating().GetRating() != 7 || last.GetNextCursor() != "rf1.h" {
		t.Fatalf("ratings %v", items)
	}
	if items[0].GetMedia().GetMediaType() != mediaSeries || items[1].GetMedia().GetMediaType() != mediaMovie {
		t.Fatalf("media types %v / %v", items[0].GetMedia().GetMediaType(), items[1].GetMedia().GetMediaType())
	}
	h.fake.reply(http.MethodGet, "/v1/changes", http.StatusOK, map[string]any{"data": []any{
		map[string]any{"type": "rating", "action": "delete", "changed_at": "2026-12-17T10:00:00Z", "target": "movie",
			"ids": map[string]any{"refract": "m1"}, "episode": nil, "item": nil},
		map[string]any{"type": "rating", "action": "delete", "changed_at": "2026-12-17T10:00:00Z", "target": "episode",
			"ids": nil, "episode": map[string]any{"season": 1, "number": 1}, "item": nil},
	}, "next_cursor": "h2", "has_more": false})
	items, last, _ = h.traverse(t, kindRating, "rf1.h", 50)
	if last.GetCompleteSnapshot() || len(items) != 1 || !items[0].GetRating().GetRemoved() || items[0].GetProviderItemKey() != "movie:m1" {
		t.Fatalf("tombstones %v", items)
	}
}

func TestListFamiliesAreCompleteSnapshots(t *testing.T) {
	h := newHarness(t)
	listed := work("movie", "m1", 603, "A")
	listed["status"], listed["added_at"], listed["updated_at"] = "planned", "2026-03-01T00:00:00Z", "2026-03-02T00:00:00Z"
	h.fake.reply(http.MethodGet, "/v1/watchlist", http.StatusOK, page("", listed))
	dropped := work("show", "s1", 1399, "S")
	dropped["status"], dropped["added_at"], dropped["updated_at"] = "dropped", "2026-03-01T00:00:00Z", "2026-04-01T00:00:00Z"
	h.fake.on(http.MethodGet, "/v1/library", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("status") != "dropped" || r.URL.Query().Get("type") != "show" {
			t.Errorf("library query %v", r.URL.Query())
		}
		writeJSON(w, http.StatusOK, page("", dropped))
	})
	fav := work("show", "s1", 1399, "S")
	fav["favorited_at"] = "2026-05-01T00:00:00Z"
	h.fake.reply(http.MethodGet, "/v1/favorites", http.StatusOK, page("", fav))
	progress := func(percent float64) map[string]any {
		return map[string]any{"type": "episode", "movie": nil, "show": work("show", "s1", 1399, "S"),
			"episode": map[string]any{"season": 2, "number": 4}, "progress_percent": percent, "position_seconds": 600,
			"duration_seconds": 2400, "state": "paused", "source": "plex", "updated_at": "2026-12-16T22:00:00Z"}
	}
	h.fake.reply(http.MethodGet, "/v1/progress", http.StatusOK, page("", progress(25), progress(100)))

	cases := []struct {
		kind  pluginv1.WatchSyncRemoteStateKind
		check func(*pluginv1.WatchSyncRemoteState) bool
	}{
		{kindWatchlist, func(s *pluginv1.WatchSyncRemoteState) bool {
			return s.GetWatchlist().GetListedAt().AsTime().Format("01-02") == "03-01" && s.GetProviderItemKey() == "movie:m1"
		}},
		{kindDropped, func(s *pluginv1.WatchSyncRemoteState) bool {
			return s.GetDropped().GetListedAt().AsTime().Format("01-02") == "04-01" && s.GetMedia().GetMediaType() == mediaSeries
		}},
		{kindFavorite, func(s *pluginv1.WatchSyncRemoteState) bool {
			return s.GetFavorite() != nil && s.GetProviderItemKey() == "show:s1"
		}},
		{kindProgress, func(s *pluginv1.WatchSyncRemoteState) bool {
			return s.GetProgress().GetProgressPercent() == 25 && s.GetProviderItemKey() == "episode:s1:2:4"
		}},
	}
	for _, c := range cases {
		items, last, _ := h.traverse(t, c.kind, "rf1.whatever", 50)
		if !last.GetCompleteSnapshot() || last.GetNextCursor() != "" || len(items) != 1 || !c.check(items[0]) {
			t.Fatalf("%v: complete=%v cursor=%q items=%v", c.kind, last.GetCompleteSnapshot(), last.GetNextCursor(), items)
		}
	}
	if len(h.fake.calls(http.MethodGet, "/v1/changes")) != 0 {
		t.Fatal("a list family read the change feed")
	}
}

func TestListStateFaults(t *testing.T) {
	h := newHarness(t)
	if resp := h.list(t, kindWatchlist, "", "garbage", 50); resp.GetFault().GetCode() != codeInvalidReq {
		t.Fatalf("bad token %v", resp)
	}
	h.fake.on(http.MethodGet, "/v1/watchlist", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "120")
		problem(w, http.StatusTooManyRequests, "RATE_LIMITED", "")
	})
	if resp := h.list(t, kindWatchlist, "", "", 50); resp.GetFault().GetCode() != codeRateLimited {
		t.Fatalf("429 %v", resp)
	}
	h.fake.on(http.MethodGet, "/v1/watchlist", problemHandler(http.StatusUnauthorized, "INVALID_TOKEN", ""))
	h.fake.on(http.MethodPost, "/api/auth/oauth2/token", oauthError(http.StatusBadRequest, "invalid_grant"))
	if resp := h.list(t, kindWatchlist, "", "", 50); resp.GetFault().GetCode() != codeInvalidCred {
		t.Fatalf("401 %v", resp)
	}
	// An endpoint this Refract does not serve yet is retried later.
	if resp := h.list(t, kindFavorite, "", "", 50); resp.GetFault().GetCode() != codeTemporary {
		t.Fatalf("404 %v", resp)
	}
}

func TestEmptyPagesAreSkippedWithinBounds(t *testing.T) {
	h := newHarness(t)
	h.fake.reply(http.MethodGet, "/v1/changes/head", http.StatusOK, map[string]any{"cursor": "h"})
	h.fake.reply(http.MethodGet, "/v1/history/episodes", http.StatusOK, page(""))
	h.fake.reply(http.MethodGet, "/v1/history/movies", http.StatusOK, page(""))
	h.fake.reply(http.MethodGet, "/v1/history/rewatches", http.StatusOK, page(""))
	resp := h.list(t, kindWatched, "", "", 50)
	if resp.GetNextPageToken() != "" || resp.GetNextCursor() != "rf1.h" || !resp.GetCompleteSnapshot() {
		t.Fatalf("empty history %v", resp)
	}
}

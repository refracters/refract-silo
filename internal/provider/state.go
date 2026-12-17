package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/refracters/refract-silo/internal/refract"
)

const (
	kindWatched   = pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED
	kindProgress  = pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS
	kindFavorite  = pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_FAVORITE
	kindWatchlist = pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST
	kindRating    = pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING
	kindDropped   = pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_DROPPED

	// Refract serves at most 200 items a page, 500 changes a feed page.
	maxListLimit  = 200
	maxFeedLimit  = 500
	defaultLimit  = 50
	cursorPrefix  = "rf1."
	tokenVersion  = 1
	modeFull      = "full"
	modeFeed      = "feed"
	maxReadsACall = 3
)

// allKinds are the state families this plugin serves, in the order a
// traversal that names none reads them.
var allKinds = []pluginv1.WatchSyncRemoteStateKind{kindWatched, kindProgress, kindFavorite, kindWatchlist, kindRating, kindDropped}

// A phase is one Refract list a full traversal reads.
type phase struct {
	kind pluginv1.WatchSyncRemoteStateKind
	name string
}

// phasesOf lists the Refract lists that make up a full read of kinds.
func phasesOf(kinds []pluginv1.WatchSyncRemoteStateKind) []phase {
	var phases []phase
	for _, kind := range kinds {
		switch kind {
		case kindWatched:
			phases = append(phases, phase{kind, "episodes"}, phase{kind, "movies"}, phase{kind, "rewatches"})
		case kindProgress:
			phases = append(phases, phase{kind, "progress"})
		case kindFavorite:
			phases = append(phases, phase{kind, "favorites"})
		case kindWatchlist:
			phases = append(phases, phase{kind, "watchlist"})
		case kindRating:
			phases = append(phases, phase{kind, "ratings_show"}, phase{kind, "ratings_movie"})
		case kindDropped:
			phases = append(phases, phase{kind, "dropped"})
		}
	}
	return phases
}

// feedKind reports whether a family follows Refract's change feed after its
// first full read. Watched history and ratings are in the feed, removals
// included. Favorites and resume points are not; the watchlist and dropped
// shows are, but only as library moves that carry no previous status, so
// those families are read whole each time and handed over as complete lists.
func feedKind(kind pluginv1.WatchSyncRemoteStateKind) bool {
	return kind == kindWatched || kind == kindRating
}

// pageToken carries a traversal from one page to the next. It is opaque to
// the host and never persisted.
type pageToken struct {
	Version int     `json:"v"`
	Mode    string  `json:"m"`
	Kinds   []int32 `json:"k"`
	Phase   int     `json:"p,omitempty"`
	Cursor  string  `json:"c,omitempty"`
	Head    string  `json:"h,omitempty"`
	Page    int     `json:"n"`
}

func encodeToken(token pageToken) string {
	data, _ := json.Marshal(token)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeToken(raw string) (pageToken, bool) {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return pageToken{}, false
	}
	var token pageToken
	if json.Unmarshal(data, &token) != nil || token.Version != tokenVersion ||
		(token.Mode != modeFull && token.Mode != modeFeed) || len(token.Kinds) == 0 {
		return pageToken{}, false
	}
	return token, true
}

func kindsOf(token pageToken) []pluginv1.WatchSyncRemoteStateKind {
	kinds := make([]pluginv1.WatchSyncRemoteStateKind, 0, len(token.Kinds))
	for _, kind := range token.Kinds {
		kinds = append(kinds, pluginv1.WatchSyncRemoteStateKind(kind))
	}
	return kinds
}

func kindNumbers(kinds []pluginv1.WatchSyncRemoteStateKind) []int32 {
	numbers := make([]int32, 0, len(kinds))
	for _, kind := range kinds {
		numbers = append(numbers, int32(kind))
	}
	return numbers
}

// ListRemoteState reads one state family from Refract. The first traversal
// of watched history or ratings takes the change feed's head, reads the lists
// whole (a complete snapshot) and returns the head as its cursor; later
// traversals read only the changes since that cursor (an incremental delta,
// removals as tombstones). When Refract refuses the cursor (410
// SYNC_RESET_REQUIRED) the traversal becomes a full read again. The other
// families are complete snapshots every time.
func (s *Server) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	ss, sessionFault := s.newSession(req.GetContext(), true)
	if sessionFault != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: sessionFault}, nil
	}
	reader := &stateReader{ss: ss, limit: pageLimit(req.GetPageSize())}
	response := reader.read(ctx, req)
	response.UpdatedCredentials = ss.updated
	return response, nil
}

func pageLimit(pageSize int32) int {
	switch {
	case pageSize <= 0:
		return defaultLimit
	case pageSize > maxListLimit:
		return maxListLimit
	}
	return int(pageSize)
}

type stateReader struct {
	ss       *session
	limit    int
	skipped  int
	warnings []string
}

func (r *stateReader) read(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) *pluginv1.WatchSyncListRemoteStateResponse {
	if raw := strings.TrimSpace(req.GetPageToken()); raw != "" {
		token, ok := decodeToken(raw)
		if !ok {
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault(codeInvalidReq, "Silo sent a page token this plugin did not write.")}
		}
		if token.Mode == modeFeed {
			return r.feedPage(ctx, token, true)
		}
		return r.fullPage(ctx, token)
	}
	kinds := requestedKinds(req.GetStateKinds())
	if len(kinds) == 0 {
		// Only families this plugin does not serve were asked for.
		return &pluginv1.WatchSyncListRemoteStateResponse{}
	}
	followsFeed := len(kinds) == 1 && feedKind(kinds[0])
	if followsFeed {
		if cursor, ok := strings.CutPrefix(strings.TrimSpace(req.GetCursor()), cursorPrefix); ok && cursor != "" {
			response := r.feedPage(ctx, pageToken{Version: tokenVersion, Mode: modeFeed, Kinds: kindNumbers(kinds), Cursor: cursor}, false)
			if response != nil {
				return response
			}
			// Refract refused the cursor: read everything again.
		}
	}
	token := pageToken{Version: tokenVersion, Mode: modeFull, Kinds: kindNumbers(kinds)}
	if followsFeed {
		// The head comes first: a change made while the lists are read then
		// reaches Silo twice, never zero times.
		var head refract.ChangesHead
		if _, err := r.ss.do(ctx, refract.Request{Method: http.MethodGet, Path: "/v1/changes/head"}, &head); err != nil {
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: pageFault(err)}
		}
		if strings.TrimSpace(head.Cursor) == "" {
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault(codeTemporary, "Refract returned no change-feed cursor.")}
		}
		token.Head = head.Cursor
	}
	return r.fullPage(ctx, token)
}

// requestedKinds keeps the families this plugin serves. An empty request
// means every family, as hosts that predate state_kinds expect.
func requestedKinds(requested []pluginv1.WatchSyncRemoteStateKind) []pluginv1.WatchSyncRemoteStateKind {
	if len(requested) == 0 {
		return slices.Clone(allKinds)
	}
	var kinds []pluginv1.WatchSyncRemoteStateKind
	for _, kind := range allKinds {
		if slices.Contains(requested, kind) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// fullPage reads the next page of a full traversal. It reads on while a page
// brings nothing and lists remain, up to maxReadsACall Refract requests.
func (r *stateReader) fullPage(ctx context.Context, token pageToken) *pluginv1.WatchSyncListRemoteStateResponse {
	phases := phasesOf(kindsOf(token))
	response := &pluginv1.WatchSyncListRemoteStateResponse{CompleteSnapshot: true}
	for reads := 0; ; reads++ {
		if token.Phase >= len(phases) {
			return r.finish(response, token.Head)
		}
		items, next, err := r.readPhase(ctx, phases[token.Phase], token.Cursor)
		if err != nil {
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: pageFault(err)}
		}
		response.Items = append(response.Items, items...)
		if next != "" {
			token.Cursor = next
		} else {
			token.Phase++
			token.Cursor = ""
		}
		if token.Phase >= len(phases) {
			return r.finish(response, token.Head)
		}
		if len(response.Items) > 0 || reads+1 >= maxReadsACall {
			token.Page++
			response.NextPageToken = encodeToken(token)
			r.addWarnings(response)
			return response
		}
	}
}

func (r *stateReader) finish(response *pluginv1.WatchSyncListRemoteStateResponse, head string) *pluginv1.WatchSyncListRemoteStateResponse {
	if head != "" {
		response.NextCursor = cursorPrefix + head
	}
	r.addWarnings(response)
	return response
}

func (r *stateReader) addWarnings(response *pluginv1.WatchSyncListRemoteStateResponse) {
	if r.skipped > 0 {
		r.warnings = append(r.warnings, fmt.Sprintf("Skipped %d Refract items without a TMDB, IMDb or TheTVDB id.", r.skipped))
		r.skipped = 0
	}
	response.Warnings = append(response.Warnings, r.warnings...)
	r.warnings = nil
}

// feedPage reads the change feed from token.Cursor. On the first page of a
// traversal (continuing=false) a cursor Refract refuses returns nil, so the
// caller starts a full read; later, the traversal fails and the next sync
// starts over from the stored cursor.
func (r *stateReader) feedPage(ctx context.Context, token pageToken, continuing bool) *pluginv1.WatchSyncListRemoteStateResponse {
	kinds := kindsOf(token)
	response := &pluginv1.WatchSyncListRemoteStateResponse{CompleteSnapshot: false}
	limit := min(r.limit, maxFeedLimit)
	for reads := 0; ; reads++ {
		var page refract.ChangesPage
		_, err := r.ss.do(ctx, refract.Request{
			Method: http.MethodGet,
			Path:   "/v1/changes",
			Query:  url.Values{"cursor": {token.Cursor}, "limit": {strconv.Itoa(limit)}},
		}, &page)
		if err != nil {
			if apiErr, ok := refract.AsAPIError(err); ok &&
				(apiErr.Status == http.StatusGone || apiErr.Status == http.StatusBadRequest && apiErr.Code == "INVALID_CURSOR") {
				if !continuing && reads == 0 {
					return nil
				}
				return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault(codeTemporary, msgResetRequested)}
			}
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: pageFault(err)}
		}
		for _, change := range page.Data {
			if item := r.fromChange(kinds, change); item != nil {
				response.Items = append(response.Items, item)
			}
		}
		if strings.TrimSpace(page.NextCursor) != "" {
			token.Cursor = page.NextCursor
		}
		if !page.HasMore {
			response.NextCursor = cursorPrefix + token.Cursor
			r.addWarnings(response)
			return response
		}
		if len(response.Items) > 0 || reads+1 >= maxReadsACall {
			token.Page++
			response.NextPageToken = encodeToken(token)
			r.addWarnings(response)
			return response
		}
	}
}

// ── Lists ───────────────────────────────────────────────────────────────────

func (r *stateReader) readPhase(ctx context.Context, p phase, cursor string) ([]*pluginv1.WatchSyncRemoteState, string, error) {
	query := url.Values{"limit": {strconv.Itoa(r.limit)}}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	switch p.name {
	case "episodes":
		return readList(ctx, r, "/v1/history/episodes", query, r.fromEpisodeWatch)
	case "movies":
		items, next, err := readList(ctx, r, "/v1/history/movies", query, r.fromMoviePlay)
		return mergePlays(items), next, err
	case "rewatches":
		items, next, err := readList(ctx, r, "/v1/history/rewatches", query, r.fromShowRewatch)
		return mergePlays(items), next, err
	case "progress":
		return readList(ctx, r, "/v1/progress", query, r.fromProgress)
	case "favorites":
		return readList(ctx, r, "/v1/favorites", query, r.fromFavorite)
	case "watchlist":
		return readList(ctx, r, "/v1/watchlist", query, r.fromWatchlistItem)
	case "ratings_show", "ratings_movie":
		query.Set("target", strings.TrimPrefix(p.name, "ratings_"))
		return readList(ctx, r, "/v1/ratings", query, r.fromRating)
	case "dropped":
		query.Set("status", "dropped")
		query.Set("type", "show")
		return readList(ctx, r, "/v1/library", query, r.fromDroppedItem)
	}
	return nil, "", nil
}

func readList[T any](ctx context.Context, r *stateReader, path string, query url.Values, convert func(T) *pluginv1.WatchSyncRemoteState) ([]*pluginv1.WatchSyncRemoteState, string, error) {
	var page refract.Page[T]
	if _, err := r.ss.do(ctx, refract.Request{Method: http.MethodGet, Path: path, Query: query}, &page); err != nil {
		return nil, "", err
	}
	items := make([]*pluginv1.WatchSyncRemoteState, 0, len(page.Data))
	for _, row := range page.Data {
		if item := convert(row); item != nil {
			items = append(items, item)
		}
	}
	next := ""
	if page.HasMore && page.NextCursor != nil {
		next = *page.NextCursor
	}
	return items, next, nil
}

// mergePlays folds several plays of one title on a page into one watched
// state: the number of plays, and the latest of them.
func mergePlays(items []*pluginv1.WatchSyncRemoteState) []*pluginv1.WatchSyncRemoteState {
	byKey := make(map[string]*pluginv1.WatchSyncRemoteState, len(items))
	merged := items[:0]
	for _, item := range items {
		existing, ok := byKey[item.GetProviderItemKey()]
		if !ok {
			byKey[item.GetProviderItemKey()] = item
			merged = append(merged, item)
			continue
		}
		existing.Watched.PlayCount += item.GetWatched().GetPlayCount()
		latest := item.GetWatched().GetLastWatchedAt()
		current := existing.GetWatched().GetLastWatchedAt()
		if latest != nil && (current == nil || latest.AsTime().After(current.AsTime())) {
			existing.Watched.LastWatchedAt = latest
		}
	}
	return merged
}

// ── Conversions ─────────────────────────────────────────────────────────────

func (r *stateReader) fromEpisodeWatch(watch refract.EpisodeWatch) *pluginv1.WatchSyncRemoteState {
	media, key, ok := episodeMedia(watch.Show, watch.Episode, watch.EpisodeTMDBID)
	if !ok {
		r.skipped++
		return nil
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Watched: &pluginv1.WatchSyncRemoteWatchedState{
			PlayCount:     int32(1 + max(0, watch.RewatchCount)),
			LastWatchedAt: factTimestamp(watch.WatchedAt),
		},
	}
}

func (r *stateReader) fromMoviePlay(play refract.MoviePlay) *pluginv1.WatchSyncRemoteState {
	play.Movie.Type = "movie"
	media, key, ok := workMedia(play.Movie)
	if !ok {
		r.skipped++
		return nil
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Watched:         &pluginv1.WatchSyncRemoteWatchedState{PlayCount: 1, LastWatchedAt: factTimestamp(play.WatchedAt)},
	}
}

// fromShowRewatch keeps episode rewatches: they carry the date of the
// latest viewing, which the episode's own row (its first watch) does not.
// Season and whole-show rewatches name no episode and are left out.
func (r *stateReader) fromShowRewatch(rewatch refract.ShowRewatch) *pluginv1.WatchSyncRemoteState {
	if rewatch.Scope != "episode" || rewatch.Episode == nil {
		return nil
	}
	media, key, ok := episodeMedia(rewatch.Show, *rewatch.Episode, nil)
	if !ok {
		r.skipped++
		return nil
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Watched:         &pluginv1.WatchSyncRemoteWatchedState{PlayCount: 1, LastWatchedAt: factTimestamp(rewatch.WatchedAt)},
	}
}

func (r *stateReader) fromProgress(progress refract.Progress) *pluginv1.WatchSyncRemoteState {
	if progress.UpdatedAt == nil || progress.ProgressPercent < 0 || progress.ProgressPercent >= 100 {
		return nil
	}
	var media *pluginv1.WatchSyncMedia
	var key string
	var ok bool
	switch {
	case progress.Type == "movie" && progress.Movie != nil:
		work := *progress.Movie
		work.Type = "movie"
		media, key, ok = workMedia(work)
	case progress.Type == "episode" && progress.Show != nil && progress.Episode != nil:
		media, key, ok = episodeMedia(*progress.Show, *progress.Episode, nil)
	default:
		return nil
	}
	if !ok {
		r.skipped++
		return nil
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Progress: &pluginv1.WatchSyncRemoteProgressState{
			ProgressPercent: progress.ProgressPercent,
			PausedAt:        timestampOrNil(progress.UpdatedAt),
		},
	}
}

func (r *stateReader) fromFavorite(favorite refract.Favorite) *pluginv1.WatchSyncRemoteState {
	media, key, ok := workMedia(favorite.Work)
	if !ok {
		r.skipped++
		return nil
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Favorite:        &pluginv1.WatchSyncRemoteListState{ListedAt: timestampOrNil(favorite.FavoritedAt)},
	}
}

func (r *stateReader) fromWatchlistItem(item refract.LibraryItem) *pluginv1.WatchSyncRemoteState {
	media, key, ok := workMedia(item.Work)
	if !ok {
		r.skipped++
		return nil
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Watchlist:       &pluginv1.WatchSyncRemoteListState{ListedAt: timestampOrNil(item.AddedAt)},
	}
}

func (r *stateReader) fromDroppedItem(item refract.LibraryItem) *pluginv1.WatchSyncRemoteState {
	if item.Type != "show" || item.Status != "dropped" {
		return nil
	}
	media, key, ok := workMedia(item.Work)
	if !ok {
		r.skipped++
		return nil
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Dropped:         &pluginv1.WatchSyncRemoteListState{ListedAt: timestampOrNil(item.UpdatedAt)},
	}
}

// fromRating keeps show and movie ratings: Silo rates no episodes.
func (r *stateReader) fromRating(rating refract.Rating) *pluginv1.WatchSyncRemoteState {
	if (rating.Target != "show" && rating.Target != "movie") || rating.Work == nil || rating.Value < 1 || rating.Value > 10 {
		return nil
	}
	work := *rating.Work
	work.Type = rating.Target
	media, key, ok := workMedia(work)
	if !ok {
		r.skipped++
		return nil
	}
	ratedAt := rating.UpdatedAt
	if ratedAt == nil {
		ratedAt = rating.RatedAt
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           media,
		Rating:          &pluginv1.WatchSyncRemoteRatingState{Rating: int32(rating.Value), RatedAt: timestampOrNil(ratedAt)},
	}
}

// fromChange turns one feed change into the state of the traversal's family,
// or nil when the change belongs to another family or names nothing Silo
// keeps. Watched history has no removal in Silo's contract, so deleted
// watches are skipped; a removed rating is a tombstone.
func (r *stateReader) fromChange(kinds []pluginv1.WatchSyncRemoteStateKind, change refract.Change) *pluginv1.WatchSyncRemoteState {
	upsert := change.Action == "upsert" && change.HasItem()
	switch change.Type {
	case "episode_watch":
		if !slices.Contains(kinds, kindWatched) || !upsert {
			return nil
		}
		var watch refract.EpisodeWatch
		if change.DecodeItem(&watch) != nil {
			r.skipped++
			return nil
		}
		return r.fromEpisodeWatch(watch)
	case "movie_play":
		if !slices.Contains(kinds, kindWatched) || !upsert {
			return nil
		}
		var play refract.MoviePlay
		if change.DecodeItem(&play) != nil {
			r.skipped++
			return nil
		}
		return r.fromMoviePlay(play)
	case "show_rewatch":
		if !slices.Contains(kinds, kindWatched) || !upsert {
			return nil
		}
		var rewatch refract.ShowRewatch
		if change.DecodeItem(&rewatch) != nil {
			r.skipped++
			return nil
		}
		return r.fromShowRewatch(rewatch)
	case "rating":
		if !slices.Contains(kinds, kindRating) || (change.Target != "show" && change.Target != "movie") {
			return nil
		}
		if upsert {
			var rating refract.Rating
			if change.DecodeItem(&rating) != nil {
				r.skipped++
				return nil
			}
			return r.fromRating(rating)
		}
		if change.Action != "delete" || change.Ids == nil || !refractIDPattern.MatchString(change.Ids.Refract) {
			return nil
		}
		kind := keyMovie
		if change.Target == "show" {
			kind = keyShow
		}
		return &pluginv1.WatchSyncRemoteState{
			ProviderItemKey: titleKey(kind, change.Ids.Refract),
			Rating:          &pluginv1.WatchSyncRemoteRatingState{Removed: true},
		}
	}
	return nil
}

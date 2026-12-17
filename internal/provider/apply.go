package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/refracters/refract-silo/internal/refract"
)

const (
	// maxPlayPages bounds the movie history read to find one movie's plays
	// when Silo marks it unwatched.
	maxPlayPages = 25
	// After this many events in a row that could not reach Refract, the rest
	// of the batch is not tried: Silo sends it again later.
	maxTransportFailures = 3
	// Refract accepts positions and durations up to a week.
	maxProgressSeconds = 604800
)

// ApplyEvents sends Silo's changes to Refract, one event after the other, in
// order. Every write is safe to repeat: PUT and DELETE set a state, and each
// POST carries an Idempotency-Key derived from the event ID, so a redelivered
// event is replayed by Refract instead of logged twice.
func (s *Server) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	ss, sessionFault := s.newSession(req.GetContext(), true)
	if sessionFault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: sessionFault}, nil
	}
	settingsCtx := req.GetContext()
	applier := &applier{ss: ss, logRewatches: logRewatches(settingsCtx), capabilityID: settingsCtx.GetCapabilityId()}
	response := &pluginv1.WatchSyncApplyEventsResponse{}
	seen := make(map[string]bool, len(req.GetEvents()))
	var stop *outcome
	transportFailures := 0
	for _, event := range req.GetEvents() {
		id := event.GetEventId()
		if seen[id] {
			// A duplicate ID is the same event delivered twice: it is
			// applied once and answered once.
			continue
		}
		seen[id] = true
		var result outcome
		switch {
		case stop != nil:
			result = *stop
		case id == "":
			result = rejected(codeInvalidReq, "Silo sent an event without an ID.")
		default:
			var connErr *connectionError
			result, connErr = applier.apply(ctx, event)
			if connErr != nil {
				// The whole batch fails; Silo ignores the results and sends
				// every event again once the connection is fixed.
				return &pluginv1.WatchSyncApplyEventsResponse{UpdatedCredentials: ss.updated, Fault: connErr.fault}, nil
			}
		}
		if result.status == statusRetry {
			switch {
			case result.fault.GetCode() == codeRateLimited:
				// Refract's limit is per account: the rest of the batch
				// would hit it too.
				stop = &result
			case result.fault.GetSafeMessage() == msgUnreachable:
				transportFailures++
				if transportFailures >= maxTransportFailures {
					stop = &result
				}
			case result.fault.GetSafeMessage() == msgOutOfTime:
				stop = &result
			}
		} else {
			transportFailures = 0
		}
		response.Results = append(response.Results, &pluginv1.WatchSyncApplyResult{EventId: id, Status: result.status, Fault: result.fault})
	}
	response.UpdatedCredentials = ss.updated
	return response, nil
}

type applier struct {
	ss           *session
	logRewatches bool
	capabilityID string
}

// apply sends one event. It returns a connectionError when the failure
// concerns the whole connection.
func (a *applier) apply(ctx context.Context, event *pluginv1.WatchSyncEvent) (outcome, *connectionError) {
	result, err := a.dispatch(ctx, event)
	if err != nil {
		return classify(err)
	}
	return result, nil
}

func (a *applier) dispatch(ctx context.Context, event *pluginv1.WatchSyncEvent) (outcome, error) {
	media := event.GetMedia()
	if media == nil {
		return rejected(codeInvalidReq, "Silo sent an event without media."), nil
	}
	switch event.GetOperation() {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED:
		finished := event.GetOrigin() == pluginv1.WatchSyncOrigin_WATCH_SYNC_ORIGIN_PLAYBACK_COMPLETION
		return a.markWatched(ctx, event, idempotencySeed(event), finished)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED:
		return a.markUnwatched(ctx, event)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_FAVORITE:
		return a.titleWrite(ctx, event, "Refract keeps favorites for movies and shows only.", func(id string) (outcome, error) {
			return a.addFavorite(ctx, id)
		})
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FAVORITE:
		return a.titleWrite(ctx, event, "Refract keeps favorites for movies and shows only.", func(id string) (outcome, error) {
			return a.deleteState(ctx, "/v1/favorites/"+id)
		})
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_TO_WATCHLIST:
		return a.titleWrite(ctx, event, "Refract's watchlist holds movies and shows only.", func(id string) (outcome, error) {
			return a.addToWatchlist(ctx, id)
		})
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_FROM_WATCHLIST:
		return a.titleWrite(ctx, event, "Refract's watchlist holds movies and shows only.", func(id string) (outcome, error) {
			return a.removeFromWatchlist(ctx, id)
		})
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING:
		return a.setRating(ctx, event)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING:
		return a.removeRating(ctx, event)
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_DROPPED:
		return a.seriesWrite(ctx, event, func(id string) (outcome, error) { return a.markDropped(ctx, id) })
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_UNMARK_DROPPED:
		return a.seriesWrite(ctx, event, func(id string) (outcome, error) { return a.unmarkDropped(ctx, id) })
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START:
		return a.scrobble(ctx, event, "playing")
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE:
		return a.scrobble(ctx, event, "paused")
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP:
		return a.scrobble(ctx, event, "stopped")
	}
	return rejected(codeInvalidReq, fmt.Sprintf("This version of the Refract plugin does not handle %s.", event.GetOperation())), nil
}

// titleWrite resolves a movie or a show and runs write on its Refract id. An
// id Refract no longer knows (404) is resolved again from the external ids
// once, in case the stored key named a title Refract has since merged.
func (a *applier) titleWrite(ctx context.Context, event *pluginv1.WatchSyncEvent, notTitle string, write func(id string) (outcome, error)) (outcome, error) {
	media := event.GetMedia()
	if media.GetMediaType() != mediaMovie && media.GetMediaType() != mediaSeries {
		return rejected(codeInvalidReq, notTitle), nil
	}
	id, err := a.ss.resolveTitle(ctx, media, event.GetProviderItemKey())
	if err != nil {
		return outcome{}, err
	}
	result, err := write(id)
	if refract.IsStatus(err, http.StatusNotFound) {
		a.ss.forget(id)
		fresh, resolveErr := a.ss.resolveTitle(ctx, media, "")
		if resolveErr != nil || fresh == id {
			return rejected(codePermanent, "Refract no longer knows "+describe(media)+"."), nil
		}
		return write(fresh)
	}
	return result, err
}

func (a *applier) seriesWrite(ctx context.Context, event *pluginv1.WatchSyncEvent, write func(id string) (outcome, error)) (outcome, error) {
	if event.GetMedia().GetMediaType() != mediaSeries {
		return rejected(codeInvalidReq, "Only a show can be dropped on Refract."), nil
	}
	return a.titleWrite(ctx, event, "Only a show can be dropped on Refract.", write)
}

// ── Watched ─────────────────────────────────────────────────────────────────

// idempotencySeed names one play for Idempotency-Keys. A play scrobbled to
// its end and the same play exported later share the watch history id, so
// they share their keys and Refract logs the play once.
func idempotencySeed(event *pluginv1.WatchSyncEvent) string {
	if id := event.GetWatchHistoryId(); id != "" {
		return "history:" + id
	}
	if event.GetOperation() == pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP && event.GetPlaybackSessionId() != "" {
		return "session:" + event.GetPlaybackSessionId()
	}
	return "event:" + event.GetEventId()
}

func (a *applier) idempotencyKey(seed, purpose string) string {
	sum := sha256.Sum256([]byte(a.capabilityID + "\x00" + seed + "\x00" + purpose))
	return "silo-" + hex.EncodeToString(sum[:16])
}

func watchedAtBody(event *pluginv1.WatchSyncEvent) map[string]any {
	body := map[string]any{}
	if at := event.GetOccurredAt(); at != nil && at.IsValid() && at.AsTime().Unix() > 0 {
		body["watched_at"] = at.AsTime().UTC().Format(time.RFC3339)
	}
	return body
}

// markWatched logs a play. clearResume also removes the title's resume
// point once the play is recorded, for a playback Silo saw finish.
func (a *applier) markWatched(ctx context.Context, event *pluginv1.WatchSyncEvent, seed string, clearResume bool) (outcome, error) {
	media := event.GetMedia()
	var result outcome
	var err error
	switch media.GetMediaType() {
	case mediaMovie:
		result, err = a.titleWrite(ctx, event, "", func(id string) (outcome, error) {
			return a.logMoviePlay(ctx, event, id, seed)
		})
	case mediaEpisode:
		result, err = a.markEpisodeWatched(ctx, event, seed)
	default:
		return rejected(codeInvalidReq, "Refract records watches of movies and episodes; Silo sent a show."), nil
	}
	if err == nil && clearResume && (result.status == statusApplied || result.status == statusNoChange) {
		a.clearProgress(ctx, event)
	}
	return result, err
}

func (a *applier) logMoviePlay(ctx context.Context, event *pluginv1.WatchSyncEvent, movieID, seed string) (outcome, error) {
	if !a.logRewatches {
		watched, err := a.movieWatched(ctx, movieID)
		if err != nil {
			return outcome{}, err
		}
		if watched {
			return noChange(), nil
		}
	}
	body := watchedAtBody(event)
	body["movie_id"] = movieID
	var answer refract.MoviePlayResult
	resp, err := a.ss.do(ctx, refract.Request{
		Method:  http.MethodPost,
		Path:    "/v1/history/movies",
		Body:    body,
		Headers: map[string]string{"Idempotency-Key": a.idempotencyKey(seed, "movie-play:"+movieID)},
	}, &answer)
	if err != nil {
		return outcome{}, err
	}
	if resp.Status == http.StatusOK || answer.Result == "duplicate" {
		return noChange(), nil
	}
	return applied(), nil
}

// movieWatched reports whether the member has watched the movie: a watched
// movie is in the library as completed.
func (a *applier) movieWatched(ctx context.Context, movieID string) (bool, error) {
	var item refract.LibraryItem
	_, err := a.ss.do(ctx, refract.Request{Method: http.MethodGet, Path: "/v1/library/" + movieID}, &item)
	if refract.IsStatus(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return item.Status == "completed" || item.RewatchCount > 0, nil
}

func (a *applier) markEpisodeWatched(ctx context.Context, event *pluginv1.WatchSyncEvent, seed string) (outcome, error) {
	episode, err := a.ss.resolveEpisode(ctx, event.GetMedia(), event.GetProviderItemKey())
	if err != nil {
		return outcome{}, err
	}
	resp, err := a.ss.do(ctx, refract.Request{
		Method: http.MethodPut,
		Path:   episodePath("/v1/history/episodes", episode),
		Body:   watchedAtBody(event),
	}, nil)
	if err != nil {
		return outcome{}, err
	}
	if resp.Status == http.StatusCreated {
		return applied(), nil
	}
	// Watched already. A new play is a rewatch, when the connection logs
	// them. Refract counts a viewing within 30 minutes of the episode's last
	// one as the same viewing, which keeps a redelivered first watch from
	// becoming a rewatch.
	if !a.logRewatches {
		return noChange(), nil
	}
	body := watchedAtBody(event)
	body["show_id"] = episode.id
	body["season"] = episode.season
	body["number"] = episode.number
	var answer refract.ShowRewatchResult
	resp, err = a.ss.do(ctx, refract.Request{
		Method:  http.MethodPost,
		Path:    "/v1/history/rewatches",
		Body:    body,
		Headers: map[string]string{"Idempotency-Key": a.idempotencyKey(seed, "episode-rewatch:"+episodeKey(episode.id, episode.season, episode.number))},
	}, &answer)
	if err != nil {
		if apiErr, ok := refract.AsAPIError(err); ok && apiErr.Status == http.StatusConflict && apiErr.Detail == "not_watched" {
			// Unmarked meanwhile: the next delivery marks it again.
			return retry(codeTemporary, "The episode was unmarked on Refract while Silo sent this play.", 0), nil
		}
		return outcome{}, err
	}
	if resp.Status == http.StatusOK || answer.Result == "duplicate" {
		return noChange(), nil
	}
	return applied(), nil
}

func episodePath(prefix string, episode resolved) string {
	return fmt.Sprintf("%s/%s/%d/%d", prefix, episode.id, episode.season, episode.number)
}

func (a *applier) markUnwatched(ctx context.Context, event *pluginv1.WatchSyncEvent) (outcome, error) {
	switch event.GetMedia().GetMediaType() {
	case mediaEpisode:
		episode, err := a.ss.resolveEpisode(ctx, event.GetMedia(), event.GetProviderItemKey())
		if err != nil {
			return outcome{}, err
		}
		return a.deleteState(ctx, episodePath("/v1/history/episodes", episode))
	case mediaMovie:
		return a.titleWrite(ctx, event, "", func(id string) (outcome, error) { return a.removeMoviePlays(ctx, id) })
	}
	return rejected(codeInvalidReq, "Refract unmarks movies and episodes; Silo sent a show."), nil
}

// removeMoviePlays removes every play of a movie: rewatches first, since
// Refract keeps the first watch while rewatches remain.
func (a *applier) removeMoviePlays(ctx context.Context, movieID string) (outcome, error) {
	var first, rewatches []string
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxPlayPages {
			return rejected(codePermanent, "This movie history is too long to search here; unmark the movie in the Refract app."), nil
		}
		query := url.Values{"limit": {"200"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var plays refract.Page[refract.MoviePlay]
		if _, err := a.ss.do(ctx, refract.Request{Method: http.MethodGet, Path: "/v1/history/movies", Query: query}, &plays); err != nil {
			return outcome{}, err
		}
		for _, play := range plays.Data {
			if play.Movie.Ids.Refract != movieID || play.ID == "" {
				continue
			}
			if play.Kind == "first_watch" {
				first = append(first, play.ID)
			} else {
				rewatches = append(rewatches, play.ID)
			}
		}
		if !plays.HasMore || plays.NextCursor == nil || *plays.NextCursor == "" {
			break
		}
		cursor = *plays.NextCursor
	}
	if len(first)+len(rewatches) == 0 {
		return noChange(), nil
	}
	for _, id := range append(rewatches, first...) {
		_, err := a.ss.do(ctx, refract.Request{Method: http.MethodDelete, Path: "/v1/history/movies/" + url.PathEscape(id)}, nil)
		if apiErr, ok := refract.AsAPIError(err); ok && apiErr.Status == http.StatusConflict && apiErr.Detail == "unlisted_rewatches" {
			return rejected(codePermanent, "Refract holds rewatches of this movie without a date; remove them in the Refract app."), nil
		}
		if err != nil {
			return outcome{}, err
		}
	}
	return applied(), nil
}

// ── Lists, ratings, dropped ─────────────────────────────────────────────────

func (a *applier) deleteState(ctx context.Context, path string) (outcome, error) {
	if _, err := a.ss.do(ctx, refract.Request{Method: http.MethodDelete, Path: path}, nil); err != nil {
		return outcome{}, err
	}
	return applied(), nil
}

func (a *applier) putState(ctx context.Context, path string, body any) (outcome, error) {
	resp, err := a.ss.do(ctx, refract.Request{Method: http.MethodPut, Path: path, Body: body}, nil)
	if err != nil {
		return outcome{}, err
	}
	if resp.Status == http.StatusCreated {
		return applied(), nil
	}
	return noChange(), nil
}

func (a *applier) addFavorite(ctx context.Context, id string) (outcome, error) {
	result, err := a.putState(ctx, "/v1/favorites/"+id, nil)
	if apiErr, ok := refract.AsAPIError(err); ok && apiErr.Code == "FAVORITES_CAP" {
		return rejected(codePermanent, "Refract's favorites for this kind of title are full; remove one in the Refract app to add another."), nil
	}
	return result, err
}

func (a *applier) addToWatchlist(ctx context.Context, id string) (outcome, error) {
	result, err := a.putState(ctx, "/v1/watchlist/"+id, nil)
	if apiErr, ok := refract.AsAPIError(err); ok && apiErr.Status == http.StatusConflict && apiErr.Code == "IN_LIBRARY" {
		status := apiErr.Detail
		if status == "" {
			status = "another status"
		}
		return rejected(codePermanent, "The title is already in the Refract library as "+status+", so Refract keeps it off the watchlist."), nil
	}
	return result, err
}

func (a *applier) removeFromWatchlist(ctx context.Context, id string) (outcome, error) {
	result, err := a.deleteState(ctx, "/v1/watchlist/"+id)
	if apiErr, ok := refract.AsAPIError(err); ok && apiErr.Status == http.StatusConflict && apiErr.Code == "IN_LIBRARY" {
		if apiErr.Detail == "has_rating_review_or_history" {
			return rejected(codePermanent, "Refract keeps this title on the watchlist because it carries a rating, a review or a play; remove it in the Refract app."), nil
		}
		// Tracked with another status: it is not on the watchlist.
		return noChange(), nil
	}
	return result, err
}

func ratingPath(media *pluginv1.WatchSyncMedia) (string, bool) {
	switch media.GetMediaType() {
	case mediaMovie:
		return "/v1/ratings/movies/", true
	case mediaSeries:
		return "/v1/ratings/shows/", true
	}
	return "", false
}

func (a *applier) setRating(ctx context.Context, event *pluginv1.WatchSyncEvent) (outcome, error) {
	value := event.GetRating()
	if value < 1 || value > 10 {
		return rejected(codeInvalidReq, "A rating goes from 1 to 10."), nil
	}
	body := map[string]any{"value": value}
	if event.GetMedia().GetMediaType() == mediaEpisode {
		episode, err := a.ss.resolveEpisode(ctx, event.GetMedia(), event.GetProviderItemKey())
		if err != nil {
			return outcome{}, err
		}
		result, err := a.putState(ctx, episodePath("/v1/ratings/episodes", episode), body)
		return ratingApplied(result), err
	}
	prefix, ok := ratingPath(event.GetMedia())
	if !ok {
		return rejected(codeInvalidReq, "Refract rates movies, shows and episodes."), nil
	}
	return a.titleWrite(ctx, event, "", func(id string) (outcome, error) {
		result, err := a.putState(ctx, prefix+id, body)
		return ratingApplied(result), err
	})
}

// ratingApplied reports a rating write as applied: Refract answers 200 both
// when the rating was already this value and when it changed.
func ratingApplied(result outcome) outcome {
	if result.status == statusNoChange {
		return applied()
	}
	return result
}

func (a *applier) removeRating(ctx context.Context, event *pluginv1.WatchSyncEvent) (outcome, error) {
	if event.GetMedia().GetMediaType() == mediaEpisode {
		episode, err := a.ss.resolveEpisode(ctx, event.GetMedia(), event.GetProviderItemKey())
		if err != nil {
			return outcome{}, err
		}
		return a.deleteState(ctx, episodePath("/v1/ratings/episodes", episode))
	}
	prefix, ok := ratingPath(event.GetMedia())
	if !ok {
		return rejected(codeInvalidReq, "Refract rates movies, shows and episodes."), nil
	}
	return a.titleWrite(ctx, event, "", func(id string) (outcome, error) {
		return a.deleteState(ctx, prefix+id)
	})
}

func (a *applier) markDropped(ctx context.Context, id string) (outcome, error) {
	result, err := a.putState(ctx, "/v1/library/"+id, map[string]any{"status": "dropped"})
	if err != nil {
		return outcome{}, err
	}
	// 200 is also "moved to dropped": both are the state Silo asked for.
	if result.status == statusNoChange {
		return applied(), nil
	}
	return result, nil
}

// unmarkDropped puts a dropped show back where its progress places it: in
// progress once an episode is watched, on the watchlist otherwise. A show
// that is not dropped is left alone.
func (a *applier) unmarkDropped(ctx context.Context, id string) (outcome, error) {
	var item refract.LibraryItem
	_, err := a.ss.do(ctx, refract.Request{Method: http.MethodGet, Path: "/v1/library/" + id}, &item)
	if refract.IsStatus(err, http.StatusNotFound) {
		return noChange(), nil
	}
	if err != nil {
		return outcome{}, err
	}
	if item.Status != "dropped" {
		return noChange(), nil
	}
	status := "planned"
	if item.Progress != nil && item.Progress.WatchedEpisodes > 0 {
		status = "in_progress"
	}
	if _, err := a.putState(ctx, "/v1/library/"+id, map[string]any{"status": status}); err != nil {
		return outcome{}, err
	}
	return applied(), nil
}

// ── Playback ────────────────────────────────────────────────────────────────

// scrobble mirrors live playback into Refract's resume points. Refract
// answers 204 and keeps no position past 90 % of the duration. A stop Silo
// counts as completed logs the play, under the same keys as the export of
// that play, and clears the resume point.
func (a *applier) scrobble(ctx context.Context, event *pluginv1.WatchSyncEvent, state string) (outcome, error) {
	media := event.GetMedia()
	if media.GetMediaType() != mediaMovie && media.GetMediaType() != mediaEpisode {
		return rejected(codeInvalidReq, "Refract follows playback of movies and episodes only."), nil
	}
	if state == "stopped" && event.GetCompleted() {
		return a.markWatched(ctx, event, idempotencySeed(event), true)
	}
	duration := roundSeconds(event.GetDurationSeconds())
	if duration <= 0 || duration > maxProgressSeconds {
		// Refract keeps a resume point only against a known duration.
		return noChange(), nil
	}
	body := map[string]any{
		"position_seconds": min(roundSeconds(event.GetPositionSeconds()), duration),
		"duration_seconds": duration,
		"state":            state,
	}
	if media.GetMediaType() == mediaEpisode {
		episode, err := a.ss.resolveEpisode(ctx, media, event.GetProviderItemKey())
		if err != nil {
			return outcome{}, err
		}
		if _, err := a.ss.do(ctx, refract.Request{Method: http.MethodPut, Path: episodePath("/v1/progress/episodes", episode), Body: body}, nil); err != nil {
			return outcome{}, err
		}
		return applied(), nil
	}
	return a.titleWrite(ctx, event, "", func(id string) (outcome, error) {
		if _, err := a.ss.do(ctx, refract.Request{Method: http.MethodPut, Path: "/v1/progress/movies/" + id, Body: body}, nil); err != nil {
			return outcome{}, err
		}
		return applied(), nil
	})
}

// clearProgress removes the resume point of a title Silo finished. It is
// best effort: the play is logged whatever happens here.
func (a *applier) clearProgress(ctx context.Context, event *pluginv1.WatchSyncEvent) {
	media := event.GetMedia()
	var path string
	switch media.GetMediaType() {
	case mediaEpisode:
		episode, err := a.ss.resolveEpisode(ctx, media, event.GetProviderItemKey())
		if err != nil {
			return
		}
		path = episodePath("/v1/progress/episodes", episode)
	case mediaMovie:
		id, err := a.ss.resolveTitle(ctx, media, event.GetProviderItemKey())
		if err != nil {
			return
		}
		path = "/v1/progress/movies/" + id
	default:
		return
	}
	_, _ = a.ss.do(ctx, refract.Request{Method: http.MethodDelete, Path: path}, nil)
}

func roundSeconds(value float64) float64 {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	rounded, _ := strconv.ParseFloat(strconv.FormatFloat(value, 'f', 3, 64), 64)
	return rounded
}

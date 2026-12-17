package provider

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/refracters/refract-silo/internal/refract"
)

const (
	mediaMovie   = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE
	mediaEpisode = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE
	mediaSeries  = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES
)

// Provider item keys name a Refract record: "movie:<refract id>",
// "show:<refract id>", "episode:<show refract id>:<season>:<number>"
// (TMDB numbering). Silo stores them and hands them back on removals, so an
// event can address the exact Refract title without a search.
const (
	keyMovie   = "movie"
	keyShow    = "show"
	keyEpisode = "episode"
)

var refractIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func titleKey(kind, refractID string) string { return kind + ":" + refractID }

func episodeKey(showID string, season, number int) string {
	return fmt.Sprintf("%s:%s:%d:%d", keyEpisode, showID, season, number)
}

// parsedKey is a provider item key this plugin wrote.
type parsedKey struct {
	kind   string
	id     string
	season int
	number int
}

func parseKey(key string) (parsedKey, bool) {
	parts := strings.Split(strings.TrimSpace(key), ":")
	switch {
	case len(parts) == 2 && (parts[0] == keyMovie || parts[0] == keyShow) && refractIDPattern.MatchString(parts[1]):
		return parsedKey{kind: parts[0], id: parts[1]}, true
	case len(parts) == 4 && parts[0] == keyEpisode && refractIDPattern.MatchString(parts[1]):
		season, err1 := strconv.Atoi(parts[2])
		number, err2 := strconv.Atoi(parts[3])
		if err1 != nil || err2 != nil || season < 0 || number < 1 {
			return parsedKey{}, false
		}
		return parsedKey{kind: keyEpisode, id: parts[1], season: season, number: number}, true
	}
	return parsedKey{}, false
}

// externalIDs turns Refract ids into Silo's external id map.
func externalIDs(ids refract.Ids) map[string]string {
	out := make(map[string]string, 3)
	if ids.TMDB != nil && *ids.TMDB > 0 {
		out["tmdb"] = strconv.FormatInt(*ids.TMDB, 10)
	}
	if ids.IMDb != nil && strings.TrimSpace(*ids.IMDb) != "" {
		out["imdb"] = strings.TrimSpace(*ids.IMDb)
	}
	if ids.TVDB != nil && *ids.TVDB > 0 {
		out["tvdb"] = strconv.FormatInt(*ids.TVDB, 10)
	}
	return out
}

// workMedia describes a show (SERIES) or a movie (MOVIE).
func workMedia(work refract.Work) (*pluginv1.WatchSyncMedia, string, bool) {
	ids := externalIDs(work.Ids)
	if len(ids) == 0 || work.Ids.Refract == "" {
		return nil, "", false
	}
	media := &pluginv1.WatchSyncMedia{
		Title:         deref(work.Title),
		OriginalTitle: deref(work.OriginalTitle),
		Year:          int32(derefInt(work.Year)),
		ExternalIds:   ids,
	}
	switch work.Type {
	case "movie":
		media.MediaType = mediaMovie
		return media, titleKey(keyMovie, work.Ids.Refract), true
	case "show":
		media.MediaType = mediaSeries
		return media, titleKey(keyShow, work.Ids.Refract), true
	}
	return nil, "", false
}

// episodeMedia describes one episode of a show, in TMDB numbering.
func episodeMedia(show refract.Work, episode refract.EpisodeRef, episodeTMDBID *int64) (*pluginv1.WatchSyncMedia, string, bool) {
	seriesIDs := externalIDs(show.Ids)
	if len(seriesIDs) == 0 || show.Ids.Refract == "" || episode.Number < 1 || episode.Season < 0 {
		return nil, "", false
	}
	media := &pluginv1.WatchSyncMedia{
		MediaType:         mediaEpisode,
		Year:              int32(derefInt(show.Year)),
		ExternalIds:       map[string]string{},
		SeriesTitle:       deref(show.Title),
		SeriesYear:        int32(derefInt(show.Year)),
		SeriesExternalIds: seriesIDs,
		SeasonNumber:      int32(episode.Season),
		EpisodeNumber:     int32(episode.Number),
	}
	if episodeTMDBID != nil && *episodeTMDBID > 0 {
		media.ExternalIds["tmdb"] = strconv.FormatInt(*episodeTMDBID, 10)
	}
	return media, episodeKey(show.Ids.Refract, episode.Season, episode.Number), true
}

func timestamp(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t.UTC()) }

func timestampOrNil(t *time.Time) *timestamppb.Timestamp {
	if t == nil || t.IsZero() {
		return nil
	}
	return timestamp(*t)
}

func factTimestamp(fact *refract.CalendarFact) *timestamppb.Timestamp {
	at, ok := fact.Instant()
	if !ok {
		return nil
	}
	return timestamp(at)
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func derefInt(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// describe names a Silo media item for a message, by its ids only.
func describe(media *pluginv1.WatchSyncMedia) string {
	var parts []string
	ids := media.GetExternalIds()
	if media.GetMediaType() == mediaEpisode {
		ids = media.GetSeriesExternalIds()
	}
	for _, namespace := range []string{"tmdb", "tvdb", "imdb"} {
		if value := strings.TrimSpace(ids[namespace]); value != "" {
			parts = append(parts, namespace+" "+value)
		}
	}
	label := "title"
	switch media.GetMediaType() {
	case mediaMovie:
		label = "movie"
	case mediaSeries:
		label = "show"
	case mediaEpisode:
		label = fmt.Sprintf("episode S%02dE%02d of show", media.GetSeasonNumber(), media.GetEpisodeNumber())
	}
	if len(parts) == 0 {
		return label + " without ids"
	}
	return label + " " + strings.Join(parts, ", ")
}

// Package refract is a small client for Refract's public API (/v1) and its
// OAuth endpoints, limited to what the Silo plugin needs. Wire shapes follow
// https://getrefract.app/developers: snake_case fields, a missing value is
// null, and unknown fields and enum values are ignored.
package refract

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Ids holds every id Refract keeps for a show or a movie. A missing id is nil.
type Ids struct {
	Refract string  `json:"refract"`
	TMDB    *int64  `json:"tmdb"`
	IMDb    *string `json:"imdb"`
	TVDB    *int64  `json:"tvdb"`
}

// Work is a show or a movie.
type Work struct {
	Type          string  `json:"type"`
	IsAnime       bool    `json:"is_anime"`
	Ids           Ids     `json:"ids"`
	Title         *string `json:"title"`
	OriginalTitle *string `json:"original_title"`
	Year          *int    `json:"year"`
}

// EpisodeRef is an episode's place in its show, in TMDB numbering.
type EpisodeRef struct {
	Season int `json:"season"`
	Number int `json:"number"`
}

// CalendarFact is a date the member lived: a day, or a local time with its
// UTC offset, and the IANA zone it was lived in.
type CalendarFact struct {
	Local string  `json:"local"`
	TZ    *string `json:"tz"`
}

// Instant converts the fact to an instant. A local time with an offset is
// exact. A bare day has no time: it becomes noon of that day in its zone, or
// noon UTC for a zone-free day, so it stays on the same calendar day for most
// readers. ok is false when the value cannot be read.
func (f *CalendarFact) Instant() (time.Time, bool) {
	if f == nil {
		return time.Time{}, false
	}
	local := strings.TrimSpace(f.Local)
	if local == "" {
		return time.Time{}, false
	}
	location := time.UTC
	if f.TZ != nil && *f.TZ != "" {
		if loaded, err := time.LoadLocation(*f.TZ); err == nil {
			location = loaded
		}
	}
	if len(local) > len("2006-01-02") {
		if parsed, err := time.Parse(time.RFC3339Nano, local); err == nil {
			return parsed.UTC(), true
		}
		// Refract writes the offset; a bare local time is read in its zone.
		if parsed, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", local, location); err == nil {
			return parsed.UTC(), true
		}
		return time.Time{}, false
	}
	day, err := time.Parse("2006-01-02", local)
	if err != nil {
		return time.Time{}, false
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, location).UTC(), true
}

// Member is the account a credential acts for.
type Member struct {
	ID          string  `json:"id"`
	Username    *string `json:"username"`
	DisplayName *string `json:"display_name"`
	AvatarURL   *string `json:"avatar_url"`
	ProfileURL  *string `json:"profile_url"`
}

// LibraryProgress is where the member is in a show.
type LibraryProgress struct {
	WatchedEpisodes int `json:"watched_episodes"`
}

// LibraryItem is a title in the member's library; status planned is the
// watchlist.
type LibraryItem struct {
	Work
	Status       string           `json:"status"`
	RewatchCount int              `json:"rewatch_count"`
	AddedAt      *time.Time       `json:"added_at"`
	UpdatedAt    *time.Time       `json:"updated_at"`
	Progress     *LibraryProgress `json:"progress"`
}

// EpisodeWatch is an episode the member has watched.
type EpisodeWatch struct {
	Show          Work          `json:"show"`
	Episode       EpisodeRef    `json:"episode"`
	EpisodeTMDBID *int64        `json:"episode_tmdb_id"`
	WatchedAt     *CalendarFact `json:"watched_at"`
	RewatchCount  int           `json:"rewatch_count"`
}

// MoviePlay is one time the member watched a movie.
type MoviePlay struct {
	ID        string        `json:"id"`
	Movie     Work          `json:"movie"`
	Kind      string        `json:"kind"`
	WatchedAt *CalendarFact `json:"watched_at"`
}

// ShowRewatch is one time the member watched an episode, a season or a show
// again.
type ShowRewatch struct {
	ID        string        `json:"id"`
	Show      Work          `json:"show"`
	Scope     string        `json:"scope"`
	Episode   *EpisodeRef   `json:"episode"`
	WatchedAt *CalendarFact `json:"watched_at"`
}

// Rating is a rating from 1 to 10 of a show, a movie or an episode.
type Rating struct {
	Target    string     `json:"target"`
	Value     int        `json:"value"`
	Work      *Work      `json:"work"`
	RatedAt   *time.Time `json:"rated_at"`
	UpdatedAt *time.Time `json:"updated_at"`
}

// Favorite is a show or a movie the member marked as a favorite.
type Favorite struct {
	Work
	FavoritedAt *time.Time `json:"favorited_at"`
}

// Progress is a resume point Refract holds for a movie or an episode.
type Progress struct {
	Type            string      `json:"type"`
	Movie           *Work       `json:"movie"`
	Show            *Work       `json:"show"`
	Episode         *EpisodeRef `json:"episode"`
	ProgressPercent float64     `json:"progress_percent"`
	PositionSeconds *float64    `json:"position_seconds"`
	DurationSeconds *float64    `json:"duration_seconds"`
	UpdatedAt       *time.Time  `json:"updated_at"`
}

// Page is one page of a list endpoint.
type Page[T any] struct {
	Data       []T     `json:"data"`
	NextCursor *string `json:"next_cursor"`
	HasMore    bool    `json:"has_more"`
}

// Change is one entry of the change feed, as the current state of what
// changed. Item is decoded by the caller according to Type.
type Change struct {
	Type      string          `json:"type"`
	Action    string          `json:"action"`
	ChangedAt *time.Time      `json:"changed_at"`
	Ids       *Ids            `json:"ids"`
	Show      *Ids            `json:"show"`
	Movie     *Ids            `json:"movie"`
	Episode   json.RawMessage `json:"episode"`
	PlayID    string          `json:"play_id"`
	RewatchID string          `json:"rewatch_id"`
	Target    string          `json:"target"`
	Item      json.RawMessage `json:"item"`
}

// HasItem reports whether the change carries a non-null item.
func (c Change) HasItem() bool {
	trimmed := strings.TrimSpace(string(c.Item))
	return trimmed != "" && trimmed != "null"
}

// DecodeItem decodes the change's item into dest.
func (c Change) DecodeItem(dest any) error {
	if !c.HasItem() {
		return fmt.Errorf("change %s has no item", c.Type)
	}
	return json.Unmarshal(c.Item, dest)
}

// ChangesPage is one page of the change feed.
type ChangesPage struct {
	Data       []Change `json:"data"`
	NextCursor string   `json:"next_cursor"`
	HasMore    bool     `json:"has_more"`
}

// ChangesHead is a cursor meaning "now".
type ChangesHead struct {
	Cursor string `json:"cursor"`
}

// SearchMatch is the one title or episode an external id names.
type SearchMatch struct {
	Type    string      `json:"type"`
	Ids     Ids         `json:"ids"`
	Show    *Work       `json:"show"`
	Episode *EpisodeRef `json:"episode"`
}

// SearchResults is the answer of /v1/search: empty when nothing matches.
type SearchResults struct {
	Data []SearchMatch `json:"data"`
}

// MoviePlayResult is the answer of POST /v1/history/movies.
type MoviePlayResult struct {
	Result string `json:"result"`
}

// ShowRewatchResult is the answer of POST /v1/history/rewatches.
type ShowRewatchResult struct {
	Result string `json:"result"`
}

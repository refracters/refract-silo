package provider

import (
	"container/list"
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/refracters/refract-silo/internal/refract"
)

const (
	resolvedTTL   = 6 * time.Hour
	unresolvedTTL = 30 * time.Minute
)

var (
	numericID = regexp.MustCompile(`^[1-9][0-9]{0,11}$`)
	imdbID    = regexp.MustCompile(`^tt[0-9]{1,12}$`)
)

// noMatchError means Refract cannot match the item's ids: Silo should not
// send it again.
type noMatchError struct{ what string }

func (e *noMatchError) Error() string { return "Refract has no match for " + e.what + "." }

// unusableMediaError means the event cannot name anything on Refract.
type unusableMediaError struct{ why string }

func (e *unusableMediaError) Error() string { return e.why }

// resolved is a Refract target: a title, or an episode of a show.
type resolved struct {
	id     string
	season int
	number int
}

// resolveTitle finds the Refract id of a movie or a show. A provider item
// key this plugin wrote names it directly; otherwise /v1/search is asked by
// TMDB id, then TheTVDB id (shows only, Refract has no TheTVDB movie ids),
// then IMDb id.
func (ss *session) resolveTitle(ctx context.Context, media *pluginv1.WatchSyncMedia, providerKey string) (string, error) {
	kind := keyMovie
	searchType := "movie"
	if media.GetMediaType() == mediaSeries {
		kind, searchType = keyShow, "show"
	} else if media.GetMediaType() != mediaMovie {
		return "", &unusableMediaError{why: "Refract keeps this only for movies and shows."}
	}
	if key, ok := parseKey(providerKey); ok && key.kind == kind {
		return key.id, nil
	}
	namespaces := []string{"tmdb", "imdb"}
	if searchType == "show" {
		namespaces = []string{"tmdb", "tvdb", "imdb"}
	}
	tried := false
	for _, namespace := range namespaces {
		value, ok := validID(namespace, media.GetExternalIds()[namespace])
		if !ok {
			continue
		}
		tried = true
		match, found, err := ss.search(ctx, namespace, value, searchType, nil)
		if err != nil {
			return "", err
		}
		if found && match.id != "" {
			return match.id, nil
		}
	}
	if !tried {
		return "", &unusableMediaError{why: "Silo sent this " + searchType + " without a TMDB, TheTVDB or IMDb id."}
	}
	return "", &noMatchError{what: describe(media)}
}

// resolveEpisode finds an episode's show and its place in TMDB numbering.
// A provider item key names it directly. Otherwise the episode's own ids are
// tried first, then its show's ids with Silo's season and episode numbers
// (TMDB numbering with a TMDB or IMDb show id, TheTVDB's aired order with a
// TheTVDB show id), then the absolute episode number.
func (ss *session) resolveEpisode(ctx context.Context, media *pluginv1.WatchSyncMedia, providerKey string) (resolved, error) {
	if media.GetMediaType() != mediaEpisode {
		return resolved{}, &unusableMediaError{why: "Silo sent an item that is not an episode."}
	}
	if key, ok := parseKey(providerKey); ok && key.kind == keyEpisode {
		return resolved{id: key.id, season: key.season, number: key.number}, nil
	}
	tried := false
	for _, namespace := range []string{"tmdb", "tvdb", "imdb"} {
		value, ok := validID(namespace, media.GetExternalIds()[namespace])
		if !ok {
			continue
		}
		tried = true
		match, found, err := ss.search(ctx, namespace, value, "episode", nil)
		if err != nil {
			return resolved{}, err
		}
		if found {
			return match, nil
		}
	}
	season, number := int(media.GetSeasonNumber()), int(media.GetEpisodeNumber())
	series := media.GetSeriesExternalIds()
	if season >= 0 && number >= 1 {
		for _, attempt := range []struct{ namespace, numbering string }{
			{"tmdb", "tmdb"}, {"tvdb", "tvdb"}, {"imdb", "tmdb"},
		} {
			value, ok := validID(attempt.namespace, series[attempt.namespace])
			if !ok {
				continue
			}
			tried = true
			match, found, err := ss.search(ctx, attempt.namespace, value, "episode", &episodeQuery{season: season, number: number, numbering: attempt.numbering})
			if err != nil {
				return resolved{}, err
			}
			if found {
				return match, nil
			}
		}
	}
	if absolute := int(media.GetAbsoluteEpisodeNumber()); absolute >= 1 {
		for _, namespace := range []string{"tvdb", "tmdb"} {
			value, ok := validID(namespace, series[namespace])
			if !ok {
				continue
			}
			tried = true
			match, found, err := ss.search(ctx, namespace, value, "episode", &episodeQuery{number: absolute, numbering: "absolute"})
			if err != nil {
				return resolved{}, err
			}
			if found {
				return match, nil
			}
		}
	}
	if !tried {
		return resolved{}, &unusableMediaError{why: "Silo sent this episode without ids for it or its show, or without its season and number."}
	}
	return resolved{}, &noMatchError{what: describe(media)}
}

type episodeQuery struct {
	season    int
	number    int
	numbering string
}

// search asks /v1/search once, through the cache. found is false when
// Refract has no match, which is cached too, for a shorter time.
func (ss *session) search(ctx context.Context, namespace, value, searchType string, episode *episodeQuery) (resolved, bool, error) {
	query := url.Values{"type": {searchType}}
	if episode != nil {
		if episode.numbering != "absolute" {
			query.Set("season", strconv.Itoa(episode.season))
		} else {
			// Refract ignores season with absolute numbering but wants the
			// pair together.
			query.Set("season", "1")
		}
		query.Set("number", strconv.Itoa(episode.number))
		query.Set("numbering", episode.numbering)
	}
	cacheKey := ss.cfg.baseURL + "|" + namespace + "|" + value + "|" + query.Encode()
	if hit, ok := ss.s.ids.get(cacheKey); ok {
		return hit.value, hit.found, nil
	}
	var out refract.SearchResults
	_, err := ss.do(ctx, refract.Request{
		Method: http.MethodGet,
		Path:   "/v1/search/" + namespace + "/" + url.PathEscape(value),
		Query:  query,
	}, &out)
	if err != nil {
		return resolved{}, false, err
	}
	for _, match := range out.Data {
		switch {
		case searchType == "episode" && match.Type == "episode" && match.Show != nil && match.Episode != nil && match.Show.Ids.Refract != "":
			result := resolved{id: match.Show.Ids.Refract, season: match.Episode.Season, number: match.Episode.Number}
			ss.s.ids.put(cacheKey, result, true)
			return result, true, nil
		case searchType != "episode" && match.Type == searchType && match.Ids.Refract != "":
			result := resolved{id: match.Ids.Refract}
			ss.s.ids.put(cacheKey, result, true)
			return result, true, nil
		}
	}
	ss.s.ids.put(cacheKey, resolved{}, false)
	return resolved{}, false, nil
}

// forget drops every cached resolution to id, after Refract said it no
// longer knows it (a title merged into another).
func (ss *session) forget(id string) { ss.s.ids.forgetValue(id) }

func validID(namespace, raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	switch namespace {
	case "tmdb", "tvdb":
		return value, numericID.MatchString(value)
	case "imdb":
		value = strings.ToLower(value)
		return value, imdbID.MatchString(value)
	}
	return "", false
}

// resolveCache is a bounded, least-recently-used map of search answers.
type resolveCache struct {
	mu      sync.Mutex
	max     int
	now     func() time.Time
	order   *list.List
	entries map[string]*list.Element
}

type cacheEntry struct {
	key     string
	value   resolved
	found   bool
	expires time.Time
}

func newResolveCache(max int, now func() time.Time) *resolveCache {
	return &resolveCache{max: max, now: now, order: list.New(), entries: make(map[string]*list.Element)}
}

func (c *resolveCache) get(key string) (cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[key]
	if !ok {
		return cacheEntry{}, false
	}
	entry := element.Value.(*cacheEntry)
	if !c.now().Before(entry.expires) {
		c.order.Remove(element)
		delete(c.entries, key)
		return cacheEntry{}, false
	}
	c.order.MoveToFront(element)
	return *entry, true
}

func (c *resolveCache) put(key string, value resolved, found bool) {
	ttl := resolvedTTL
	if !found {
		ttl = unresolvedTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := &cacheEntry{key: key, value: value, found: found, expires: c.now().Add(ttl)}
	if element, ok := c.entries[key]; ok {
		element.Value = entry
		c.order.MoveToFront(element)
		return
	}
	c.entries[key] = c.order.PushFront(entry)
	for c.order.Len() > c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*cacheEntry).key)
	}
}

func (c *resolveCache) forgetValue(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, element := range c.entries {
		if element.Value.(*cacheEntry).value.id == id {
			c.order.Remove(element)
			delete(c.entries, key)
		}
	}
}

func (c *resolveCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

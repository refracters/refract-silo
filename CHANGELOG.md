# Changelog

All notable changes to this plugin are listed here. Versions follow
[Semantic Versioning](https://semver.org/).

## 0.1.0 — unreleased

First version.

- Connect a Silo profile to Refract with a code approved on getrefract.app (device sign-in,
  renewed automatically) or with a personal key (`rfk_…`).
- Silo → Refract: watched movies and episodes (rewatches optional, on by default), unwatched,
  live playback as resume points, favorites, watchlist, ratings 1 to 10, dropped shows.
- Refract → Silo: watched history and ratings (whole at first, then from Refract's change
  feed), resume points, favorites, watchlist and dropped shows.
- Titles matched by TMDB, TheTVDB or IMDb id; episodes also by season and number, TMDB or
  TheTVDB order, or absolute number.
- Every write is safe to repeat; Refract's rate limit is respected per account.

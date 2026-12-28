# Changelog

All notable changes to this plugin are listed here. Versions follow
[Semantic Versioning](https://semver.org/).

## 0.1.1 — 2026-12-28

- Security fixes only; nothing changes in how the plugin works. Built with Go 1.26.12 instead
  of 1.26.0 (TLS, certificates, HTTP) and with golang.org/x/net 0.65.0 instead of 0.58.0
  (HTTP/2, domain names).

## 0.1.0 — 2026-12-17

First version.

- Connect a Silo profile to Refract with a code approved on getrefract.app (device sign-in,
  renewed automatically) or with a personal key (`rfk_…`).
- Silo → Refract: watched movies and episodes (rewatches optional, on by default), live
  playback as resume points, favorites, watchlist, ratings 1 to 10, dropped shows.
- Refract → Silo: watched history and ratings (whole at first, then from Refract's change
  feed), resume points, favorites, watchlist and dropped shows.
- Titles matched by TMDB, TheTVDB or IMDb id; episodes also by season and number, TMDB or
  TheTVDB order, or absolute number.
- Every write is safe to repeat; Refract's rate limit is respected per account.

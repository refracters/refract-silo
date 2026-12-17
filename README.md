# Refract for Silo

A [Silo](https://github.com/Silo-Server) plugin that keeps a Silo profile and a
[Refract](https://getrefract.app) account in step: what you watch in Silo is logged on
Refract, and what you log on Refract shows up in Silo.

It is a `watch_sync_provider.v1` plugin built on the
[Silo plugin SDK](https://github.com/Silo-Server/silo-plugin-sdk), talking to Refract's
public API (`https://getrefract.app/v1`).

## What it syncs

| | Silo → Refract | Refract → Silo |
|---|---|---|
| Watched movies and episodes | Each play is logged; a new play of a title already watched is a rewatch (setting below) | Watched episodes and movies, with play counts and the latest watch date |
| Unwatched | — (Silo keeps watch history when a title is marked unwatched and sends providers no removal) | — (Silo does not take removals from a provider) |
| Live playback | Playing, pausing and stopping update Refract's resume point; a finished play is logged and its resume point cleared | Resume points (Plex, Jellyfin, Emby and API clients alike) |
| Favorites | Movies and shows; removals too when removal sync is on for the connection | Movies and shows |
| Watchlist | Movies and shows; removals too when removal sync is on for the connection | The whole watchlist |
| Ratings (1 to 10) | Movies, shows and episodes | Movies and shows (Silo keeps no episode ratings) |
| Dropped shows | Drop and undrop | Dropped shows |

Titles are matched by TMDB id first, then TheTVDB, then IMDb. Episodes are matched by their
own ids, then by their show's ids with the season and episode number (TMDB or TheTVDB order),
then by absolute number.

Watched history and ratings are read whole the first time, then only what changed since the
last sync (Refract's change feed). The other lists are read whole at every sync.

## Install

In Silo, as an administrator:

1. **Admin → Plugins → Catalog → Add repository**, paste
   `https://refracters.github.io/refract-silo/manifest.json`.
2. **Refract** now shows in the catalog: install it.

Or download the binary for your server (`plugin-linux-amd64`, `plugin-linux-arm64` or
`plugin-darwin-arm64`) from the [releases](https://github.com/refracters/refract-silo/releases)
and upload it under **Admin → Plugins → Catalog**. `checksums.txt` lists each binary's SHA-256.

## Connect

In **Settings → Watch Providers**, pick one of the two ways in:

- **Refract**: Silo shows a code. Open the address it gives (`https://getrefract.app/device`),
  sign in to Refract and approve. The connection renews itself.
- **Refract (personal key)**: paste a key created in the Refract app under *Settings →
  Connections → Personal keys*. It starts with `rfk_` and needs `profile:read`,
  `library:write`, `history:write` and `ratings:write`.

Connection setting:

- **Log rewatches** (on by default): a new play of a title already watched is logged as a
  rewatch. Off, only the first watch is recorded.

Plugin settings (administrators), both optional:

- **Refract address**: another Refract service than `https://getrefract.app`.
- **Client ID**: the OAuth client the device sign-in uses. The default is Refract's published
  client for this plugin, `https://getrefract.app/developers/clients/silo.json`.

## Privacy

The plugin sends data to one place: the Refract address in the plugin settings. It sends what
the sync needs: the external ids of the titles you watch, list or rate, watch dates, ratings,
playback positions and durations. It sends no file names, paths, library contents beyond those
titles, IP addresses of your devices, or usage statistics, and it has no telemetry.

Silo stores the connection's credentials (the Refract token or personal key) encrypted and
passes them to the plugin for each call; the plugin keeps nothing on disk. Disconnecting in
Silo stops the sync; to revoke Silo's access on Refract's side, remove it under *Settings → Connections →
Apps you've allowed* (or revoke the personal key under *Personal keys*) in the Refract app.

What Refract does with your data is in [Refract's privacy policy](https://getrefract.app/privacy).

## Good to know

- Refract keeps no resume point past 90 % of a title: the credits are not something to resume.
- Refract limits favorites per kind of title; past the limit, Silo's favorite is not added.
- A title already in the Refract library (in progress, completed, dropped) stays off the
  watchlist, as in the Refract app.
- Refract keeps a title on the watchlist while it carries a rating, a review or a play; such a
  removal is refused.
- Silo reports every refused item as "not found by provider" in the sync history, whatever
  the reason; the reasons above are the ones Refract gives.
- Season and whole-show rewatches logged on Refract name no episode, so Silo does not import
  them as plays.
- Undropping a show puts it back in progress when an episode is watched, on the watchlist
  otherwise.

## Development

Go (version in `go.mod`).

```sh
make test       # unit tests against a fake Refract API
make build      # ./refract-silo for this machine
make manifest   # print the manifest the plugin serves
make repository VERSION=0.1.0   # dist/: binaries, checksums.txt, manifest.json (repository index)
```

A release is a pushed tag `vX.Y.Z` matching `manifest.json`'s version:
`.github/workflows/release.yml` builds, tests, publishes the release assets and puts the
repository index on GitHub Pages.

## License

Apache License 2.0, see [LICENSE](LICENSE).

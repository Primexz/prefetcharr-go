<div align="center">

# prefetcharr-go

<a href="https://github.com/Primexz/prefetcharr-go">
    <img src="./assets/gopher.png" width="350" />
</a>


prefetcharr-go watches active Jellyfin sessions and asks Sonarr to search upcoming TV seasons. With Radarr configured, it also searches for the next movie in the franchise a viewer is watching.

[![Release](https://github.com/Primexz/prefetcharr-go/actions/workflows/release.yml/badge.svg)](https://github.com/Primexz/prefetcharr-go/actions/workflows/release.yml)
[![golangci-lint](https://github.com/Primexz/prefetcharr-go/actions/workflows/golangci.yml/badge.svg)](https://github.com/Primexz/prefetcharr-go/actions/workflows/golangci.yml)

</div>


## Behavior

On each poll, prefetcharr-go reads active Jellyfin sessions. For episodes, it resolves the parent series TVDB ID, finds that series in Sonarr, and searches configured future seasons.

With `seasons_ahead: 1`, `min_season_progress_percent: 0`, and `include_current_season: false`, watching `S01E01` searches season 2. Set `seasons_ahead: 2` to search seasons 2 and 3.

Set `min_season_progress_percent` to wait until later in the current season before prefetching. For example, with a 10 episode season, `min_season_progress_percent: 30` means episodes 1 and 2 do not trigger prefetching, while episode 3 and later do.

Already searched seasons are deduplicated for 7 days to avoid submitting the same Sonarr search every poll.

### Movie collections

Set `radarr.url` and `radarr.api_key` to enable movie prefetch alongside Sonarr. Movie playback triggers prefetch once it reaches `min_movie_progress_percent`, which defaults to 50. Set it to 0 to trigger on the first playback poll. The `allowed_users` list applies to both movies and episodes.

Radarr identifies the movie's TMDB franchise and supplies its members through **Collections**. For a franchise that does not appear there yet, add one of its movies to Radarr and let Radarr refresh its metadata. Movie prefetch uses the Radarr API key for both steps.

By default, the service targets only the next movie in release order. Watching *Anaconda* (1997) halfway through can trigger a search for *Anacondas: The Hunt for the Blood Orchid* (2004). If the next movie is excluded, on disk, or unavailable, the service stops there. Set `prefetch.search_all_collection_movies: true` to search all eligible missing movies in the collection.

Next-movie selection uses release years and looks up exact release dates when needed to order movies from the same year. If Radarr lacks the dates needed to pick the next movie, that playback poll skips the search.

The service adds released or in-cinema movies using the collection's root folder, quality profile, and minimum availability. It monitors and searches missing movies once Radarr considers them available. A successful search submission is deduplicated per movie for 7 days while the service is running.

## ⚙️ Configuration

Copy `config.example.yaml` and fill in the API keys:

```yaml
interval: 300s
log_level: debug

prefetch:
  seasons_ahead: 1
  min_season_progress_percent: 0
  include_current_season: false
  search_complete_seasons: false
  min_movie_progress_percent: 50
  search_all_collection_movies: false

notifications:
  enabled: false
  urls: []
  events:
    - search_submitted

jellyfin:
  url: http://jellyfin:8096
  api_key: your-jellyfin-api-key

sonarr:
  url: http://sonarr:8989
  api_key: your-sonarr-api-key

# radarr:
#   url: http://radarr:7878
#   api_key: your-radarr-api-key

allowed_users: []
```

Notifications use [shoutrrr](https://github.com/nicholas-fedor/shoutrrr) URLs, so the same config can target Discord, Gotify, ntfy, Slack, SMTP, webhooks, and other supported services. Notification delivery is best-effort: failures are logged with notification URLs redacted and do not stop polling or searching.

```yaml
notifications:
  enabled: true
  urls:
    - ntfy://ntfy.sh/prefetcharr-alerts
  events:
    - search_submitted
    - radarr_movie_added
    - radarr_search_submitted
```

Supported events are:

- `search_submitted` reports a Sonarr season search submission. This is the default when `events` is omitted.
- `radarr_movie_added` reports movies successfully added during a collection check, including movies that are still waiting for availability.
- `radarr_search_submitted` reports the movies in a search command accepted by Radarr.

Radarr events are opt-in. Each notification lists the movies for that event together with their collection and the playback that triggered it.

## 🐳 Docker Compose

Create `./prefetcharr-go/config.yaml` from `config.example.yaml`, then run prefetcharr-go with Docker Compose:

```yaml
services:
  prefetcharr:
    image: ghcr.io/primexz/prefetcharr-go:latest
    container_name: prefetcharr-go
    networks:
      - arr
    volumes:
      - ./prefetcharr:/config:ro
    restart: always
```

The container expects the configuration file at `/config/config.yaml`, so with the volume above your local config must be placed at:

```text
./prefetcharr/config.yaml
```

Start the container with:

```sh
docker compose up -d
```

## 💻 Run

```sh
go run ./cmd/prefetcharr -config config.yaml
```

## 🛠 Build

```sh
go build -o prefetcharr-go ./cmd/prefetcharr
```

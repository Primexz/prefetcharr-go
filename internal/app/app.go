package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"go.uber.org/zap"
)

const dedupeTTL = 7 * 24 * time.Hour

type App struct {
	cfg           Config
	log           *zap.Logger
	jellyfin      *JellyfinClient
	sonarr        *SonarrClient
	radarr        *RadarrClient
	dedupe        *dedupe[seasonKey]
	movieSearches *dedupe[int32]
	notifier      *notifier
}

func New(cfg Config, log *zap.Logger) (*App, error) {
	notifier, err := newNotifier(cfg.Notifications, log)
	if err != nil {
		return nil, err
	}

	app := &App{
		cfg:      cfg,
		log:      log,
		jellyfin: NewJellyfinClient(cfg.Jellyfin),
		sonarr:   NewSonarrClient(cfg.Sonarr),
		dedupe:   newDedupe[seasonKey](dedupeTTL),
		notifier: notifier,
	}
	if cfg.Radarr != nil {
		app.radarr = NewRadarrClient(*cfg.Radarr)
		app.movieSearches = newDedupe[int32](dedupeTTL)
	}
	return app, nil
}

func (a *App) Run(ctx context.Context) error {
	a.log.Info("prefetcharr-go started", zap.Duration("interval", a.cfg.Interval.Duration))
	if err := a.tick(ctx); err != nil {
		a.log.Warn("poll failed", zap.Error(err))
	}

	ticker := time.NewTicker(a.cfg.Interval.Duration)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := a.tick(ctx); err != nil {
				a.log.Warn("poll failed", zap.Error(err))
			}
		}
	}
}

func (a *App) tick(ctx context.Context) error {
	items, err := a.jellyfin.NowPlaying(ctx, a.radarr != nil)
	if err != nil {
		return err
	}
	var movies []NowPlaying
	for _, np := range items {
		if !a.userAllowed(np.UserName) {
			a.log.Debug("skip user", zap.String("user", np.UserName), zap.String("title", np.Title))
			continue
		}
		if np.Movie != nil {
			movies = append(movies, np)
			continue
		}
		if err := a.prefetch(ctx, np); err != nil {
			a.log.Warn("prefetch failed",
				zap.String("title", np.Title),
				zap.Int32("tvdb_id", np.TVDBID),
				zap.Error(err),
			)
		}
	}
	var results []collectionPrefetchResult
	for _, np := range movies {
		if ctx.Err() != nil {
			break
		}
		result, err := a.prefetchCollection(ctx, np)
		if err != nil {
			a.log.Warn("movie prefetch failed", zap.String("title", np.Title), zap.Error(err))
		}
		if len(result.addedMovies) > 0 || len(result.searchedMovies) > 0 {
			results = append(results, result)
		}
	}
	for _, result := range results {
		a.notifyCollectionPrefetch(result)
	}
	return nil
}

func (a *App) prefetch(ctx context.Context, np NowPlaying) error {
	series, err := a.sonarr.SeriesByTVDB(ctx, np.TVDBID)
	if err != nil {
		return err
	}

	a.log.Info("now playing",
		zap.String("title", np.Title),
		zap.String("sonarr_title", series.GetTitle()),
		zap.Int32("tvdb_id", np.TVDBID),
		zap.Int32("season", np.Season),
		zap.Int32("episode", np.Episode),
		zap.String("user", np.UserName),
	)

	if a.cfg.Prefetch.MinSeasonProgress > 0 {
		progress, ok := seasonProgressPercent(series, np.Season, np.Episode)
		if !ok {
			a.log.Debug("skip unknown season progress",
				zap.String("title", series.GetTitle()),
				zap.Int32("season", np.Season),
				zap.Int32("episode", np.Episode),
				zap.String("user", np.UserName),
				zap.Int("min_season_progress_percent", a.cfg.Prefetch.MinSeasonProgress),
			)
			return nil
		}
		if progress < float64(a.cfg.Prefetch.MinSeasonProgress) {
			a.log.Debug("skip season below minimum progress",
				zap.String("title", series.GetTitle()),
				zap.Int32("season", np.Season),
				zap.Int32("episode", np.Episode),
				zap.Float64("season_progress_percent", progress),
				zap.Int("min_season_progress_percent", a.cfg.Prefetch.MinSeasonProgress),
				zap.String("user", np.UserName),
			)
			return nil
		}
	}

	for _, season := range targetSeasons(np.Season, a.cfg.Prefetch) {
		if !seasonExists(series, season) {
			a.log.Debug("skip missing season in Sonarr",
				zap.String("title", series.GetTitle()),
				zap.Int32("season", season),
			)
			continue
		}
		if !a.cfg.Prefetch.SearchCompleteSeasons && seasonComplete(series, season) {
			a.log.Debug("skip complete season",
				zap.String("title", series.GetTitle()),
				zap.Int32("season", season),
			)
			continue
		}

		key := seasonKey{SeriesID: series.GetId(), Season: season}
		now := time.Now()
		if a.dedupe.Seen(key, now) {
			a.log.Debug("skip recently searched season",
				zap.String("title", series.GetTitle()),
				zap.Int32("season", season),
			)
			continue
		}

		if err := a.sonarr.MonitorSeason(ctx, series, season); err != nil {
			return err
		}
		a.log.Info("searching season", zap.String("title", series.GetTitle()), zap.Int32("season", season))
		if err := a.sonarr.SearchSeason(ctx, series.GetId(), season); err != nil {
			return err
		}
		a.dedupe.Mark(key, now)
		a.notifier.Notify(notificationEventSearchSubmitted, notificationPayload{
			SeriesTitle:   series.GetTitle(),
			Season:        season,
			User:          np.UserName,
			TriggerReason: triggerReason(np),
		})
	}
	return nil
}

func (a *App) userAllowed(user string) bool {
	return len(a.cfg.AllowedUsers) == 0 || slices.Contains(a.cfg.AllowedUsers, user)
}

func triggerReason(np NowPlaying) string {
	return fmt.Sprintf("watching S%02dE%02d", np.Season, np.Episode)
}

func targetSeasons(current int32, cfg PrefetchConfig) []int32 {
	start := current + 1
	if cfg.IncludeCurrentSeason {
		start = current
	}

	seasons := make([]int32, 0, cfg.SeasonsAhead)
	for i := 0; i < cfg.SeasonsAhead; i++ {
		seasons = append(seasons, start+int32(i))
	}
	return seasons
}

package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
)

const (
	moviePrefetchTimeout = 30 * time.Second
	movieSearchReserve   = 5 * time.Second
)

type collectionPrefetchResult struct {
	collectionTitle string
	user            string
	playingTitle    string
	addedMovies     []string
	searchedMovies  []string
}

func (a *App) prefetchCollection(ctx context.Context, np NowPlaying) (collectionPrefetchResult, error) {
	var result collectionPrefetchResult
	if !np.Movie.reached(a.cfg.Prefetch.MinMovieProgress) {
		return result, nil
	}
	movieCtx, cancel := context.WithTimeout(ctx, moviePrefetchTimeout)
	defer cancel()
	// Give search submission time to run even when a collection lookup stalls.
	prepareCtx, cancelPreparation := context.WithTimeout(movieCtx, moviePrefetchTimeout-movieSearchReserve)
	defer cancelPreparation()

	tmdbID := np.Movie.TMDBID
	if tmdbID == 0 && np.Movie.ItemID != "" {
		var err error
		tmdbID, err = a.jellyfin.MovieTMDBID(prepareCtx, np.Movie.ItemID, np.UserID)
		if err != nil {
			return result, err
		}
	}
	if tmdbID == 0 {
		return result, nil
	}
	movie, err := a.radarr.movieByTMDB(prepareCtx, tmdbID)
	if err != nil {
		return result, err
	}
	if movie == nil || movie.Collection == nil || movie.Collection.TMDBID <= 0 {
		movie, err = a.radarr.lookupMovie(prepareCtx, tmdbID)
		if err != nil {
			return result, err
		}
	}
	if movie.Collection == nil || movie.Collection.TMDBID <= 0 {
		return result, nil
	}
	collection, err := a.radarr.collectionByTMDB(prepareCtx, movie.Collection.TMDBID)
	if err != nil {
		return result, err
	}
	if collection == nil {
		a.log.Debug("skip collection absent from Radarr", zap.Int32("collection_tmdb_id", movie.Collection.TMDBID))
		return result, nil
	}
	members := collection.Movies
	if !a.cfg.Prefetch.SearchAllCollectionMovies {
		next, err := a.nextCollectionMovie(prepareCtx, movie, members)
		if err != nil || next == nil {
			return result, err
		}
		members = []radarrCollectionMovie{*next}
	}
	result.collectionTitle = collection.Title
	result.user = np.UserName
	result.playingTitle = np.Title

	var movieIDs []int32
	var searchTitles []string
	var preparationErr error
	seen := make(map[int32]struct{}, len(members))
	for _, member := range members {
		if member.TMDBID <= 0 || member.TMDBID == tmdbID || member.Excluded {
			continue
		}
		if _, ok := seen[member.TMDBID]; ok {
			continue
		}
		seen[member.TMDBID] = struct{}{}
		id, added, err := a.prepareCollectionMovie(prepareCtx, member, collection)
		title := member.Title
		if title == "" && (added || id > 0) {
			title = fmt.Sprintf("TMDB %d", member.TMDBID)
		}
		if added {
			result.addedMovies = append(result.addedMovies, title)
		}
		if err != nil {
			if preparationErr = prepareCtx.Err(); preparationErr != nil {
				break
			}
			a.log.Warn("prepare collection movie failed",
				zap.Int32("collection_tmdb_id", collection.TMDBID),
				zap.Int32("tmdb_id", member.TMDBID),
				zap.Error(err),
			)
			continue
		}
		if id > 0 {
			movieIDs = append(movieIDs, id)
			searchTitles = append(searchTitles, title)
		}
	}
	if len(movieIDs) == 0 {
		return result, preparationErr
	}
	if err := a.radarr.searchMovies(movieCtx, movieIDs); err != nil {
		return result, errors.Join(preparationErr, err)
	}
	now := time.Now()
	for _, id := range movieIDs {
		a.movieSearches.Mark(id, now)
	}
	a.log.Info("movie searches submitted",
		zap.String("collection", collection.Title),
		zap.Int32("collection_tmdb_id", collection.TMDBID),
		zap.Int("movies", len(movieIDs)),
		zap.String("user", np.UserName),
	)
	result.searchedMovies = searchTitles
	return result, preparationErr
}

func (a *App) nextCollectionMovie(ctx context.Context, playing *radarrMovie, members []radarrCollectionMovie) (*radarrCollectionMovie, error) {
	year := playing.Year
	for _, member := range members {
		if member.TMDBID == playing.TMDBID && member.Year > 0 {
			year = member.Year
			break
		}
	}
	if year <= 0 {
		return nil, nil
	}

	var sameYear, later []radarrCollectionMovie
	for _, member := range members {
		if member.TMDBID <= 0 || member.TMDBID == playing.TMDBID || member.Year < year {
			continue
		}
		switch {
		case member.Year == year:
			sameYear = append(sameYear, member)
		case len(later) == 0 || member.Year < later[0].Year:
			later = append(later[:0], member)
		case member.Year == later[0].Year:
			later = append(later, member)
		}
	}
	if len(sameYear) > 0 {
		date := playing.firstReleaseDate()
		if date.IsZero() {
			details, err := a.radarr.lookupMovie(ctx, playing.TMDBID)
			if err != nil {
				return nil, err
			}
			date = details.firstReleaseDate()
		}
		if date.IsZero() {
			return nil, fmt.Errorf("missing release date for TMDB movie %d", playing.TMDBID)
		}
		next, err := a.firstCollectionMovieAfter(ctx, sameYear, date, playing.TMDBID)
		if err != nil || next != nil {
			return next, err
		}
	}
	if len(later) == 1 {
		return &later[0], nil
	}
	return a.firstCollectionMovieAfter(ctx, later, time.Time{}, 0)
}

func (a *App) firstCollectionMovieAfter(ctx context.Context, members []radarrCollectionMovie, after time.Time, afterID int32) (*radarrCollectionMovie, error) {
	var next *radarrCollectionMovie
	var nextDate time.Time
	for i := range members {
		member := &members[i]
		details, err := a.radarr.lookupMovie(ctx, member.TMDBID)
		if err != nil {
			return nil, err
		}
		date := details.firstReleaseDate()
		if date.IsZero() {
			return nil, fmt.Errorf("missing release date for TMDB movie %d", member.TMDBID)
		}
		if date.Before(after) || (date.Equal(after) && member.TMDBID <= afterID) {
			continue
		}
		if next == nil || date.Before(nextDate) || (date.Equal(nextDate) && member.TMDBID < next.TMDBID) {
			next = member
			nextDate = date
		}
	}
	return next, nil
}

func (a *App) notifyCollectionPrefetch(result collectionPrefetchResult) {
	payload := notificationPayload{
		CollectionTitle: result.collectionTitle,
		User:            result.user,
	}
	if result.playingTitle != "" {
		payload.TriggerReason = "watching " + result.playingTitle
	}
	if len(result.addedMovies) > 0 {
		payload.MovieTitles = result.addedMovies
		a.notifier.Notify(notificationEventRadarrMovieAdded, payload)
	}
	if len(result.searchedMovies) > 0 {
		payload.MovieTitles = result.searchedMovies
		a.notifier.Notify(notificationEventRadarrSearchSubmitted, payload)
	}
}

func (a *App) prepareCollectionMovie(ctx context.Context, member radarrCollectionMovie, collection *radarrCollection) (int32, bool, error) {
	movie, err := a.radarr.movieByTMDB(ctx, member.TMDBID)
	if err != nil {
		return 0, false, err
	}
	added := false
	if movie == nil {
		if member.Status != "released" && member.Status != "inCinemas" {
			return 0, false, nil
		}
		movie, err = a.radarr.addMovie(ctx, member, collection)
		if err != nil {
			return 0, false, err
		}
		added = true
	}
	if movie.HasFile || movie.MovieFileID > 0 || !movie.IsAvailable || a.movieSearches.Seen(movie.ID, time.Now()) {
		return 0, added, nil
	}
	if !movie.Monitored {
		if err := a.radarr.monitorMovie(ctx, movie.ID); err != nil {
			return 0, added, err
		}
	}
	return movie.ID, added, nil
}

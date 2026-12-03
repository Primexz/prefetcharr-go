package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	jellyfin "github.com/sj14/jellyfin-go/api"
)

type NowPlaying struct {
	Title     string
	TVDBID    int32
	Season    int32
	Episode   int32
	UserName  string
	UserID    string
	SessionID string
	Movie     *moviePlayback
}

type moviePlayback struct {
	ItemID        string
	TMDBID        int32
	RuntimeTicks  int64
	PositionTicks *int64
}

func (m moviePlayback) reached(percent int) bool {
	if percent == 0 {
		return true
	}
	if m.RuntimeTicks <= 0 || m.PositionTicks == nil || *m.PositionTicks < 0 {
		return false
	}
	progress := float64(*m.PositionTicks) / float64(m.RuntimeTicks)
	return progress >= float64(percent)/100
}

type JellyfinClient struct {
	api *jellyfin.APIClient
}

func NewJellyfinClient(cfg ServerConfig) *JellyfinClient {
	apiCfg := &jellyfin.Configuration{
		Servers: jellyfin.ServerConfigurations{{URL: strings.TrimRight(cfg.URL, "/")}},
		DefaultHeader: map[string]string{
			"Authorization": fmt.Sprintf(`MediaBrowser Token="%s"`, cfg.APIKey),
		},
	}
	return &JellyfinClient{api: jellyfin.NewAPIClient(apiCfg)}
}

func (c *JellyfinClient) NowPlaying(ctx context.Context, includeMovies bool) ([]NowPlaying, error) {
	sessions, _, err := c.api.SessionAPI.GetSessions(ctx).Execute()
	if err != nil {
		return nil, err
	}

	var result []NowPlaying
	for _, session := range sessions {
		item, ok := session.GetNowPlayingItemOk()
		if !ok || item == nil {
			continue
		}
		np := NowPlaying{
			UserName:  session.GetUserName(),
			UserID:    session.GetUserId(),
			SessionID: session.GetId(),
		}
		switch item.GetType() {
		case jellyfin.BASEITEMKIND_MOVIE:
			if includeMovies {
				state, _ := session.GetPlayStateOk()
				position, _ := state.GetPositionTicksOk()
				np.Title = item.GetName()
				np.Movie = &moviePlayback{
					ItemID:        item.GetId(),
					TMDBID:        extractTMDBID(item),
					RuntimeTicks:  item.GetRunTimeTicks(),
					PositionTicks: position,
				}
				result = append(result, np)
			}
			continue
		case jellyfin.BASEITEMKIND_EPISODE:
		default:
			continue
		}

		seriesID, ok := item.GetSeriesIdOk()
		if !ok || seriesID == nil || *seriesID == "" {
			continue
		}
		series, _, err := c.api.UserLibraryAPI.GetItem(ctx, *seriesID).UserId(session.GetUserId()).Execute()
		if err != nil {
			continue
		}
		seriesTVDBID, err := extractTVDBID(series)
		if err != nil {
			continue
		}

		season, ok := item.GetParentIndexNumberOk()
		if !ok || season == nil {
			continue
		}
		episode, ok := item.GetIndexNumberOk()
		if !ok || episode == nil {
			continue
		}

		np.Title = item.GetSeriesName()
		np.TVDBID = seriesTVDBID
		np.Season = *season
		np.Episode = *episode
		result = append(result, np)
	}
	return result, nil
}

func (c *JellyfinClient) MovieTMDBID(ctx context.Context, itemID, userID string) (int32, error) {
	req := c.api.UserLibraryAPI.GetItem(ctx, itemID)
	if userID != "" {
		req = req.UserId(userID)
	}
	item, resp, err := req.Execute()
	var urlErr *url.Error
	switch {
	case err == nil:
		return extractTMDBID(item), nil
	case ctx.Err() != nil:
		return 0, fmt.Errorf("get Jellyfin movie metadata: %w", ctx.Err())
	case resp != nil && resp.StatusCode >= 300:
		return 0, fmt.Errorf("get Jellyfin movie metadata: HTTP %d", resp.StatusCode)
	case errors.As(err, &urlErr) && urlErr.Timeout():
		return 0, fmt.Errorf("get Jellyfin movie metadata: request timed out")
	case resp == nil:
		return 0, fmt.Errorf("get Jellyfin movie metadata: request failed")
	default:
		return 0, fmt.Errorf("get Jellyfin movie metadata: invalid response")
	}
}

func extractTMDBID(item *jellyfin.BaseItemDto) int32 {
	for key, value := range item.GetProviderIds() {
		if strings.EqualFold(key, "tmdb") {
			id, err := strconv.ParseInt(value, 10, 32)
			if err == nil && id > 0 {
				return int32(id)
			}
		}
	}
	return 0
}

func extractTVDBID(item *jellyfin.BaseItemDto) (int32, error) {
	providerIDs := item.GetProviderIds()
	for _, key := range []string{"Tvdb", "TVDB", "tvdb"} {
		if value, ok := providerIDs[key]; ok && value != "" {
			id, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return 0, err
			}
			return int32(id), nil
		}
	}
	return 0, fmt.Errorf("missing TVDB provider id")
}

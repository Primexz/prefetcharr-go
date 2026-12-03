package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type RadarrClient struct {
	base   string
	apiKey string
	http   *http.Client
}

type radarrMovie struct {
	ID              int32                   `json:"id"`
	TMDBID          int32                   `json:"tmdbId"`
	Year            int                     `json:"year"`
	InCinemas       string                  `json:"inCinemas"`
	DigitalRelease  string                  `json:"digitalRelease"`
	PhysicalRelease string                  `json:"physicalRelease"`
	Monitored       bool                    `json:"monitored"`
	HasFile         bool                    `json:"hasFile"`
	MovieFileID     int32                   `json:"movieFileId"`
	IsAvailable     bool                    `json:"isAvailable"`
	Collection      *radarrCollectionLookup `json:"collection"`
}

func (movie radarrMovie) firstReleaseDate() time.Time {
	var first time.Time
	for _, value := range []string{movie.InCinemas, movie.DigitalRelease, movie.PhysicalRelease} {
		date, _, _ := strings.Cut(value, "T")
		parsed, err := time.Parse(time.DateOnly, date)
		if err == nil && (first.IsZero() || parsed.Before(first)) {
			first = parsed
		}
	}
	return first
}

type radarrCollectionLookup struct {
	TMDBID int32 `json:"tmdbId"`
}

type radarrCollection struct {
	TMDBID              int32                   `json:"tmdbId"`
	Title               string                  `json:"title"`
	RootFolderPath      string                  `json:"rootFolderPath"`
	QualityProfileID    int32                   `json:"qualityProfileId"`
	MinimumAvailability string                  `json:"minimumAvailability"`
	Tags                []int32                 `json:"tags"`
	Movies              []radarrCollectionMovie `json:"movies"`
}

type radarrCollectionMovie struct {
	TMDBID   int32  `json:"tmdbId"`
	Title    string `json:"title"`
	Year     int    `json:"year"`
	Status   string `json:"status"`
	Excluded bool   `json:"isExcluded"`
}

func NewRadarrClient(cfg ServerConfig) *RadarrClient {
	return &RadarrClient{
		base:   strings.TrimRight(strings.TrimSpace(cfg.URL), "/"),
		apiKey: cfg.APIKey,
		http: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *RadarrClient) movieByTMDB(ctx context.Context, tmdbID int32) (*radarrMovie, error) {
	var movies []radarrMovie
	if err := c.request(ctx, http.MethodGet, "/movie", tmdbQuery(tmdbID), nil, &movies); err != nil {
		return nil, err
	}
	for i := range movies {
		if movies[i].TMDBID == tmdbID && movies[i].ID > 0 {
			return &movies[i], nil
		}
	}
	return nil, nil
}

func (c *RadarrClient) lookupMovie(ctx context.Context, tmdbID int32) (*radarrMovie, error) {
	var movie radarrMovie
	if err := c.request(ctx, http.MethodGet, "/movie/lookup/tmdb", tmdbQuery(tmdbID), nil, &movie); err != nil {
		return nil, err
	}
	if movie.TMDBID != tmdbID {
		return nil, fmt.Errorf("radarr movie lookup returned the wrong TMDB ID for %d", tmdbID)
	}
	return &movie, nil
}

func (c *RadarrClient) collectionByTMDB(ctx context.Context, tmdbID int32) (*radarrCollection, error) {
	var collections []radarrCollection
	if err := c.request(ctx, http.MethodGet, "/collection", tmdbQuery(tmdbID), nil, &collections); err != nil {
		return nil, err
	}
	for i := range collections {
		if collections[i].TMDBID == tmdbID {
			return &collections[i], nil
		}
	}
	return nil, nil
}

func (c *RadarrClient) addMovie(ctx context.Context, member radarrCollectionMovie, collection *radarrCollection) (*radarrMovie, error) {
	if strings.TrimSpace(collection.RootFolderPath) == "" || collection.QualityProfileID <= 0 {
		return nil, fmt.Errorf("radarr collection %d needs a root folder and quality profile to add movies", collection.TMDBID)
	}
	body := struct {
		TMDBID              int32           `json:"tmdbId"`
		Title               string          `json:"title"`
		RootFolderPath      string          `json:"rootFolderPath"`
		QualityProfileID    int32           `json:"qualityProfileId"`
		MinimumAvailability string          `json:"minimumAvailability,omitempty"`
		Tags                []int32         `json:"tags,omitempty"`
		Monitored           bool            `json:"monitored"`
		AddOptions          movieAddOptions `json:"addOptions"`
	}{
		TMDBID:              member.TMDBID,
		Title:               member.Title,
		RootFolderPath:      collection.RootFolderPath,
		QualityProfileID:    collection.QualityProfileID,
		MinimumAvailability: collection.MinimumAvailability,
		Tags:                collection.Tags,
		Monitored:           true,
	}
	var movie radarrMovie
	if err := c.request(ctx, http.MethodPost, "/movie", nil, body, &movie); err != nil {
		return nil, err
	}
	if movie.TMDBID != member.TMDBID || movie.ID <= 0 {
		return nil, fmt.Errorf("radarr add movie returned an invalid result for TMDB ID %d", member.TMDBID)
	}
	return &movie, nil
}

type movieAddOptions struct {
	SearchForMovie bool `json:"searchForMovie"`
}

func (c *RadarrClient) monitorMovie(ctx context.Context, id int32) error {
	body := struct {
		MovieIDs  []int32 `json:"movieIds"`
		Monitored bool    `json:"monitored"`
	}{MovieIDs: []int32{id}, Monitored: true}
	return c.request(ctx, http.MethodPut, "/movie/editor", nil, body, nil)
}

func (c *RadarrClient) searchMovies(ctx context.Context, ids []int32) error {
	body := struct {
		Name     string  `json:"name"`
		MovieIDs []int32 `json:"movieIds"`
	}{Name: "MoviesSearch", MovieIDs: ids}
	return c.request(ctx, http.MethodPost, "/command", nil, body, nil)
}

func tmdbQuery(id int32) url.Values {
	return url.Values{"tmdbId": {strconv.FormatInt(int64(id), 10)}}
}

func (c *RadarrClient) request(ctx context.Context, method, path string, query url.Values, body, result any) error {
	endpoint := c.base + "/api/v3" + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var data io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode radarr %s %s request: %w", method, path, err)
		}
		data = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, data)
	if err != nil {
		return fmt.Errorf("radarr %s %s: invalid request URL", method, path)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Api-Key", c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if urlErr, ok := err.(*url.Error); ok && urlErr.Timeout() {
			return fmt.Errorf("radarr %s %s: request timed out", method, path)
		}
		return fmt.Errorf("radarr %s %s: request failed", method, path)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("radarr %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if result == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("radarr %s %s: invalid JSON response", method, path)
	}
	return nil
}

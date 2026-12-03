package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nicholas-fedor/shoutrrr/pkg/types"
	"go.uber.org/zap"
)

func TestCollectionPrefetchRetriesAndDeduplicates(t *testing.T) {
	const session = `{"UserId":"viewer-id","UserName":"viewer","NowPlayingItem":{"Type":"Movie","Id":"playing","Name":"First movie","RunTimeTicks":1000},"PlayState":{"PositionTicks":500}}`
	var mu sync.Mutex
	polls := 0
	adds := map[int32]int{}
	monitored := false
	var searches [][]int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/radarr/") && (r.Header.Get("X-Api-Key") != "radarr-key" || r.URL.Query().Has("apikey")) {
			t.Error("Radarr API key must be sent in the header")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /Sessions":
			polls++
			if polls == 4 {
				_, _ = fmt.Fprintf(w, "[%s,%s]", session, session)
			} else {
				_, _ = fmt.Fprintf(w, "[%s]", session)
			}
		case "GET /Items/playing":
			if r.URL.Query().Get("userId") != "viewer-id" {
				t.Error("Jellyfin item lookup must use the viewer's ID")
			}
			_, _ = fmt.Fprint(w, `{"ProviderIds":{"TmDb":"10"}}`)
		case "GET /radarr/api/v3/movie/lookup/tmdb":
			if r.URL.Query().Get("tmdbId") != "10" {
				t.Errorf("unexpected movie lookup: %s", r.URL.RawQuery)
			}
			_, _ = fmt.Fprint(w, `{"tmdbId":10,"collection":{"tmdbId":9}}`)
		case "GET /radarr/api/v3/collection":
			if r.URL.Query().Get("tmdbId") != "9" {
				t.Errorf("unexpected collection lookup: %s", r.URL.RawQuery)
			}
			_, _ = fmt.Fprint(w, `[{"tmdbId":9,"title":"Franchise","rootFolderPath":"/films","qualityProfileId":4,"minimumAvailability":"inCinemas","tags":[2,7],"movies":[
				{"tmdbId":10,"status":"released"},
				{"tmdbId":20,"title":"Second movie","status":"released"},
				{"tmdbId":30,"title":"Third movie","status":"inCinemas"},
				{"tmdbId":30,"status":"inCinemas"},
				{"tmdbId":40,"status":"released","isExcluded":true},
				{"tmdbId":50,"status":"released"},
				{"tmdbId":60,"status":"released"},
				{"tmdbId":70,"status":"announced"},
				{"tmdbId":80,"status":"released"}
			]}]`)
		case "GET /radarr/api/v3/movie":
			switch r.URL.Query().Get("tmdbId") {
			case "10", "70":
				_, _ = fmt.Fprint(w, `[]`)
			case "20":
				_, _ = fmt.Fprintf(w, `[{"id":120,"tmdbId":20,"monitored":%t,"isAvailable":true}]`, monitored)
			case "30":
				if adds[30] == 0 {
					_, _ = fmt.Fprint(w, `[]`)
				} else {
					_, _ = fmt.Fprint(w, `[{"id":130,"tmdbId":30,"monitored":true,"isAvailable":true}]`)
				}
			case "50":
				_, _ = fmt.Fprint(w, `[{"id":150,"tmdbId":50,"hasFile":true,"isAvailable":true}]`)
			case "60":
				_, _ = fmt.Fprint(w, `[{"id":160,"tmdbId":60,"isAvailable":false}]`)
			case "80":
				if adds[80] < 3 {
					_, _ = fmt.Fprint(w, `[]`)
				} else {
					_, _ = fmt.Fprint(w, `[{"id":180,"tmdbId":80,"monitored":true,"isAvailable":true}]`)
				}
			default:
				t.Errorf("unexpected Radarr movie filter: %s", r.URL.RawQuery)
				w.WriteHeader(http.StatusBadRequest)
			}
		case "PUT /radarr/api/v3/movie/editor":
			var body struct {
				MovieIDs  []int32
				Monitored bool
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Monitored || !reflect.DeepEqual(body.MovieIDs, []int32{120}) || monitored {
				t.Errorf("unexpected monitor request: %+v, %v", body, err)
			}
			monitored = true
			_, _ = fmt.Fprint(w, `[]`)
		case "POST /radarr/api/v3/movie":
			var body struct {
				TMDBID              int32
				RootFolderPath      string
				QualityProfileID    int
				MinimumAvailability string
				Tags                []int32
				Monitored           bool
				AddOptions          *movieAddOptions
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RootFolderPath != "/films" ||
				body.QualityProfileID != 4 || body.MinimumAvailability != "inCinemas" || !body.Monitored ||
				!reflect.DeepEqual(body.Tags, []int32{2, 7}) ||
				body.AddOptions == nil || body.AddOptions.SearchForMovie || (body.TMDBID != 30 && body.TMDBID != 80) {
				t.Errorf("unexpected add request: %+v, %v", body, err)
			}
			adds[body.TMDBID]++
			if body.TMDBID == 80 && adds[80] < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":%d,"tmdbId":%d,"monitored":true,"isAvailable":true}`, body.TMDBID+100, body.TMDBID)
		case "POST /radarr/api/v3/command":
			var body struct {
				Name     string
				MovieIDs []int32
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != "MoviesSearch" {
				t.Errorf("unexpected Radarr command: %+v, %v", body, err)
			}
			searches = append(searches, body.MovieIDs)
			if len(searches) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	app, err := New(Config{
		Jellyfin: ServerConfig{URL: server.URL, APIKey: "jellyfin-key"},
		Radarr:   &ServerConfig{URL: server.URL + "/radarr/", APIKey: "radarr-key"},
		Prefetch: PrefetchConfig{MinMovieProgress: 50, SearchAllCollectionMovies: true},
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	sender := &recordingNotificationSender{}
	app.notifier = &notifier{
		enabled: true,
		events: notificationEventSet([]string{
			notificationEventRadarrMovieAdded,
			notificationEventRadarrSearchSubmitted,
		}),
		sender: sender,
	}
	for range 4 {
		if err := app.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := [][]int32{{120, 130}, {120, 130}, {180}}; !reflect.DeepEqual(searches, want) {
		t.Errorf("search batches = %v, want %v", searches, want)
	}
	if want := map[int32]int{30: 1, 80: 3}; !reflect.DeepEqual(adds, want) {
		t.Errorf("add attempts = %v, want %v", adds, want)
	}
	const details = "\nUser: viewer\nTrigger: watching First movie"
	wantMessages := []string{
		"prefetcharr-go Radarr movies added\nCollection: Franchise\nMovies: Third movie" + details,
		"prefetcharr-go Radarr search submitted\nCollection: Franchise\nMovies: Second movie, Third movie" + details,
		"prefetcharr-go Radarr movies added\nCollection: Franchise\nMovies: TMDB 80" + details,
		"prefetcharr-go Radarr search submitted\nCollection: Franchise\nMovies: TMDB 80" + details,
	}
	if !reflect.DeepEqual(sender.messages, wantMessages) {
		t.Errorf("notification messages = %q, want %q", sender.messages, wantMessages)
	}
}

func TestCollectionPrefetchSearchesNextMovie(t *testing.T) {
	const anaconda = `[
		{"tmdbId":30,"year":2008},
		{"tmdbId":10,"year":1997},
		{"tmdbId":20,"year":2004}
	]`
	const sameYear = `[
		{"tmdbId":22,"year":2004},
		{"tmdbId":10,"year":1997},
		{"tmdbId":20,"year":2004},
		{"tmdbId":30,"year":2008},
		{"tmdbId":21,"year":2004}
	]`
	for _, tt := range []struct {
		name         string
		members      string
		playingID    string
		playingDate  string
		targetID     string
		targetOnDisk bool
		wantSearches []int32
	}{
		{name: "Anaconda sequel", members: anaconda, playingID: "10", targetID: "20", wantSearches: []int32{120}},
		{name: "last movie", members: anaconda, playingID: "30"},
		{name: "sequel on disk", members: anaconda, playingID: "10", targetID: "20", targetOnDisk: true},
		{name: "excluded sequel", members: strings.Replace(anaconda, `"tmdbId":20`, `"isExcluded":true,"tmdbId":20`, 1), playingID: "10"},
		{name: "same year sequel", members: sameYear, playingID: "20", playingDate: "2004-07-01T00:00:00Z", targetID: "21", wantSearches: []int32{121}},
		{name: "multiple sequels in next year", members: sameYear, playingID: "10", targetID: "22", wantSearches: []int32{122}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			releaseDates := map[string]string{"20": "2004-07-01T00:00:00Z", "21": "2004-08-01", "22": "2004-06-01T00:00:00"}
			var mu sync.Mutex
			var searches []int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				id := r.URL.Query().Get("tmdbId")
				switch r.Method + " " + r.URL.Path {
				case "GET /Sessions":
					_, _ = fmt.Fprintf(w, `[{"NowPlayingItem":{"Type":"Movie","ProviderIds":{"Tmdb":%q},"RunTimeTicks":1000},"PlayState":{"PositionTicks":500}}]`, tt.playingID)
				case "GET /api/v3/collection":
					_, _ = fmt.Fprintf(w, `[{"tmdbId":9,"movies":%s}]`, tt.members)
				case "GET /api/v3/movie":
					switch id {
					case tt.playingID:
						_, _ = fmt.Fprintf(w, `[{"tmdbId":%s,"id":110,"inCinemas":%q,"collection":{"tmdbId":9}}]`, id, tt.playingDate)
					case tt.targetID:
						_, _ = fmt.Fprintf(w, `[{"tmdbId":%s,"id":1%s,"monitored":true,"isAvailable":true,"hasFile":%t}]`, id, id, tt.targetOnDisk)
					default:
						t.Errorf("unexpected movie query for TMDB ID %q", id)
						w.WriteHeader(http.StatusBadRequest)
					}
				case "GET /api/v3/movie/lookup/tmdb":
					if tt.members != sameYear || releaseDates[id] == "" {
						t.Errorf("unexpected release date lookup for TMDB ID %q", id)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = fmt.Fprintf(w, `{"tmdbId":%s,"digitalRelease":%q}`, id, releaseDates[id])
				case "POST /api/v3/command":
					var body struct {
						Name     string
						MovieIDs []int32
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != "MoviesSearch" {
						t.Errorf("unexpected Radarr command: %+v, %v", body, err)
					}
					mu.Lock()
					searches = append(searches, body.MovieIDs...)
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			app, err := New(Config{
				Jellyfin: ServerConfig{URL: server.URL, APIKey: "jellyfin-key"},
				Radarr:   &ServerConfig{URL: server.URL, APIKey: "radarr-key"},
				Prefetch: PrefetchConfig{MinMovieProgress: 50},
			}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			if err := app.tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(searches, tt.wantSearches) {
				t.Errorf("searched movies = %v, want %v", searches, tt.wantSearches)
			}
		})
	}
}

func TestMoviePrefetchTimeouts(t *testing.T) {
	const playing = `{"NowPlayingItem":{"Type":"Movie","ProviderIds":{"Tmdb":"10"}}}`
	const slowViewer = `{"NowPlayingItem":{"Type":"Movie","ProviderIds":{"Tmdb":"40"}}}`
	for _, tt := range []struct {
		name      string
		sessions  string
		members   string
		slowMovie string
	}{
		{
			name:      "prepared searches survive a slow collection member",
			sessions:  "[" + playing + "]",
			members:   `[{"tmdbId":20},{"tmdbId":30}]`,
			slowMovie: "30",
		},
		{
			name:      "slow viewer does not starve the next viewer",
			sessions:  "[" + slowViewer + "," + playing + "]",
			members:   `[{"tmdbId":20}]`,
			slowMovie: "40",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const server = "http://prefetcharr.test"
				app, err := New(Config{
					Jellyfin: ServerConfig{URL: server, APIKey: "jellyfin-key"},
					Radarr:   &ServerConfig{URL: server, APIKey: "radarr-key"},
					Prefetch: PrefetchConfig{SearchAllCollectionMovies: true},
				}, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				var slowRequestErr error
				var searches []int32
				transport := radarrRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if err := r.Context().Err(); err != nil {
						return nil, err
					}
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "application/json")
					switch r.Method + " " + r.URL.Path {
					case "GET /Sessions":
						_, _ = fmt.Fprint(w, tt.sessions)
					case "GET /api/v3/collection":
						_, _ = fmt.Fprintf(w, `[{"tmdbId":9,"movies":%s}]`, tt.members)
					case "GET /api/v3/movie":
						switch id := r.URL.Query().Get("tmdbId"); id {
						case "10":
							_, _ = fmt.Fprint(w, `[{"tmdbId":10,"id":110,"collection":{"tmdbId":9}}]`)
						case "20":
							_, _ = fmt.Fprint(w, `[{"tmdbId":20,"id":120,"monitored":true,"isAvailable":true}]`)
						case tt.slowMovie:
							<-r.Context().Done()
							slowRequestErr = r.Context().Err()
							return nil, slowRequestErr
						default:
							t.Errorf("unexpected movie query for TMDB ID %q", id)
							w.WriteHeader(http.StatusBadRequest)
						}
					case "POST /api/v3/command":
						var body struct {
							Name     string
							MovieIDs []int32
						}
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != "MoviesSearch" {
							t.Errorf("unexpected Radarr command: %+v, %v", body, err)
						}
						searches = append(searches, body.MovieIDs...)
						w.WriteHeader(http.StatusCreated)
					default:
						t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
					return w.Result(), nil
				})
				app.jellyfin.api.GetConfig().HTTPClient = &http.Client{Transport: transport}
				app.radarr.http.Transport = transport

				if err := app.tick(context.Background()); err != nil {
					t.Fatal(err)
				}
				if slowRequestErr != context.DeadlineExceeded {
					t.Errorf("slow request error = %v, want deadline exceeded", slowRequestErr)
				}
				if !reflect.DeepEqual(searches, []int32{120}) {
					t.Errorf("searched movies = %v, want [120]", searches)
				}
			})
		})
	}
}

type recordingNotificationSender struct {
	messages []string
}

func (s *recordingNotificationSender) Send(message string, _ *types.Params) []error {
	s.messages = append(s.messages, message)
	return nil
}

func TestCollectionPrefetchPlaybackEligibility(t *testing.T) {
	for _, tt := range []struct {
		name        string
		user        string
		runtime     string
		playState   string
		threshold   int
		radarr      bool
		wantLookups int
	}{
		{name: "unknown runtime", user: "viewer", playState: `,"PlayState":{"PositionTicks":500}`, threshold: 50, radarr: true},
		{name: "unknown position", user: "viewer", runtime: `,"RunTimeTicks":1000`, threshold: 50, radarr: true},
		{name: "below threshold", user: "viewer", runtime: `,"RunTimeTicks":1000`, playState: `,"PlayState":{"PositionTicks":499}`, threshold: 50, radarr: true},
		{name: "zero threshold", user: "viewer", radarr: true, wantLookups: 1},
		{name: "user excluded", user: "other", radarr: true},
		{name: "Radarr disabled", user: "viewer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			lookups := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /Sessions":
					_, _ = fmt.Fprintf(w, `[{"UserName":%q,"NowPlayingItem":{"Type":"Movie","ProviderIds":{"Tmdb":"10"}%s}%s}]`, tt.user, tt.runtime, tt.playState)
				case "GET /api/v3/movie":
					_, _ = fmt.Fprint(w, `[{"tmdbId":10,"id":110,"collection":{"tmdbId":9}}]`)
				case "GET /api/v3/collection":
					mu.Lock()
					lookups++
					mu.Unlock()
					_, _ = fmt.Fprint(w, `[]`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			cfg := Config{
				Jellyfin:     ServerConfig{URL: server.URL, APIKey: "jellyfin-key"},
				Prefetch:     PrefetchConfig{MinMovieProgress: tt.threshold},
				AllowedUsers: []string{"viewer"},
			}
			if tt.radarr {
				cfg.Radarr = &ServerConfig{URL: server.URL, APIKey: "radarr-key"}
			}
			app, err := New(cfg, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			if err := app.tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if lookups != tt.wantLookups {
				t.Errorf("collection lookups = %d, want %d", lookups, tt.wantLookups)
			}
		})
	}
}

func TestLoadMoviePrefetchConfig(t *testing.T) {
	const base = "jellyfin: {url: 'http://jellyfin', api_key: jellyfin-key}\nsonarr: {url: 'http://sonarr', api_key: sonarr-key}\n"
	for _, tt := range []struct {
		name          string
		extra         string
		threshold     int
		radarrEnabled bool
		searchAll     bool
		wantErr       string
	}{
		{name: "old config", threshold: 50},
		{name: "Radarr enabled", extra: "radarr: {url: 'http://radarr', api_key: radarr-key}", threshold: 50, radarrEnabled: true},
		{name: "zero threshold", extra: "prefetch: {min_movie_progress_percent: 0}"},
		{name: "whole collection opt-in", extra: "prefetch: {search_all_collection_movies: true}", threshold: 50, searchAll: true},
		{name: "Radarr notification events", extra: "notifications: {events: [radarr_movie_added, radarr_search_submitted]}", threshold: 50},
		{name: "missing API key", extra: "radarr: {url: 'http://radarr'}", wantErr: "radarr.api_key"},
		{name: "missing URL", extra: "radarr: {api_key: radarr-key}", wantErr: "radarr.url"},
		{name: "out of range", extra: "prefetch: {min_movie_progress_percent: 101}", wantErr: "prefetch.min_movie_progress_percent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(base+tt.extra), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("LoadConfig error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (cfg.Radarr != nil) != tt.radarrEnabled || cfg.Prefetch.MinMovieProgress != tt.threshold || cfg.Prefetch.SearchAllCollectionMovies != tt.searchAll {
				t.Errorf("movie config = enabled %t, threshold %d, search all %t", cfg.Radarr != nil, cfg.Prefetch.MinMovieProgress, cfg.Prefetch.SearchAllCollectionMovies)
			}
		})
	}
}

func TestSeasonPrefetchWithMovieSession(t *testing.T) {
	t.Run("Radarr disabled", func(t *testing.T) {
		testSeasonPrefetchWithMovieSession(t, false)
	})
	t.Run("Radarr enabled", func(t *testing.T) {
		testSeasonPrefetchWithMovieSession(t, true)
	})
}

func testSeasonPrefetchWithMovieSession(t *testing.T, radarrEnabled bool) {
	t.Helper()
	var mu sync.Mutex
	var searched []int32
	var movieLookups int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /Sessions":
			_, _ = fmt.Fprint(w, `[
				{"NowPlayingItem":{"Type":"Movie","ProviderIds":{"Tmdb":"10"}}},
				{"UserId":"viewer-id","NowPlayingItem":{"Type":"Episode","SeriesId":"series","ParentIndexNumber":1,"IndexNumber":2}}
			]`)
		case "GET /Items/series":
			_, _ = fmt.Fprint(w, `{"ProviderIds":{"Tvdb":"42"}}`)
		case "GET /api/v3/series":
			_, _ = fmt.Fprint(w, `[{"id":4,"tvdbId":42,"monitored":true,"seasons":[{"seasonNumber":2,"monitored":true}]}]`)
		case "POST /api/v3/command":
			var body struct {
				Name         string
				SeriesID     int
				SeasonNumber int32
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != "SeasonSearch" || body.SeriesID != 4 {
				t.Errorf("unexpected Sonarr command: %+v, %v", body, err)
			}
			mu.Lock()
			searched = append(searched, body.SeasonNumber)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case "GET /radarr/api/v3/movie":
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(searched, []int32{2}) {
				t.Error("Radarr movie lookup started before the Sonarr season search")
			}
			movieLookups++
			_, _ = fmt.Fprint(w, `[{"tmdbId":10,"id":110,"collection":{"tmdbId":9}}]`)
		case "GET /radarr/api/v3/collection":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	cfg := Config{
		Jellyfin: ServerConfig{URL: server.URL, APIKey: "jellyfin-key"},
		Sonarr:   ServerConfig{URL: server.URL, APIKey: "sonarr-key"},
		Prefetch: PrefetchConfig{SeasonsAhead: 1},
	}
	if radarrEnabled {
		cfg.Radarr = &ServerConfig{URL: server.URL + "/radarr", APIKey: "radarr-key"}
	}
	app, err := New(cfg, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if radarrEnabled {
		var firstDeadline time.Time
		app.radarr.http.Transport = radarrRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) > moviePrefetchTimeout {
				t.Error("Radarr request is missing a bounded deadline")
			}
			if firstDeadline.IsZero() {
				firstDeadline = deadline
			} else if !deadline.Equal(firstDeadline) {
				t.Error("Radarr preparation requests do not share the same deadline")
			}
			return http.DefaultTransport.RoundTrip(r)
		})
	}
	if err := app.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(searched, []int32{2}) {
		t.Errorf("searched seasons = %v, want [2]", searched)
	}
	wantLookups := 0
	if radarrEnabled {
		wantLookups = 1
	}
	if movieLookups != wantLookups {
		t.Errorf("movie lookups = %d, want %d", movieLookups, wantLookups)
	}
}

type radarrRoundTripFunc func(*http.Request) (*http.Response, error)

func (f radarrRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestJellyfinMovieMetadataErrorOmitsURL(t *testing.T) {
	const proxyPath = "/proxy-credential"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != proxyPath+"/Items/playing" {
			t.Errorf("unexpected metadata path: %s", r.URL.Path)
		}
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()

	client := NewJellyfinClient(ServerConfig{URL: server.URL + proxyPath, APIKey: "jellyfin-key"})
	_, err := client.MovieTMDBID(context.Background(), "playing", "")
	if err == nil || err.Error() != "get Jellyfin movie metadata: request failed" {
		t.Fatalf("expected a URL-free metadata request error, got %v", err)
	}
}

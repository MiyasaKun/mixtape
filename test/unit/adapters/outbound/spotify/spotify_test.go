package spotify_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiber_test/internal/adapters/outbound/spotify"
	"fiber_test/internal/domain"
)

func writeJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func newTestSpotify(t *testing.T, handler http.HandlerFunc) *spotify.Spotify {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return spotify.New("client-id", "client-secret", "http://localhost/cb", spotify.WithEndpoints(srv.URL, srv.URL+"/v1"))
}

func TestListPlaylistsMapsPayloadAndSignalsNextPage(t *testing.T) {
	client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/me/playlists" {
			t.Errorf("want /v1/me/playlists, got %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Errorf("want bearer access token, got %q", got)
		}
		if got := r.URL.Query().Get("limit"); got != "50" {
			t.Errorf("want limit 50, got %q", got)
		}
		if got := r.URL.Query().Get("offset"); got != "0" {
			t.Errorf("want offset 0, got %q", got)
		}
		writeJSON(t, w, map[string]any{
			"items": []any{
				map[string]any{
					"id":            "pl-1",
					"name":          "Deep Focus",
					"description":   "Long sessions",
					"collaborative": true,
					"owner":         map[string]any{"id": "sp-1", "display_name": "Ada"},
					"items":         map[string]any{"total": 12},
					"images":        []any{map[string]any{"url": "https://img.example/cover.jpg"}},
					"external_urls": map[string]any{"spotify": "https://open.spotify.com/playlist/pl-1"},
				},
				map[string]any{
					// Legacy field name: still parsed for older responses.
					"id":            "pl-2",
					"name":          "Chill",
					"collaborative": false,
					"owner":         map[string]any{"id": "someone-else", "display_name": "Grace"},
					"tracks":        map[string]any{"total": 3},
					"images":        []any{},
					"external_urls": map[string]any{"spotify": "https://open.spotify.com/playlist/pl-2"},
				},
			},
			"next": "https://api.spotify.com/v1/me/playlists?limit=50&offset=50",
		})
	})

	page, err := client.ListPlaylists(context.Background(), "access-token", "sp-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("want 2 playlists, got %d", len(page.Items))
	}

	first := page.Items[0]
	if first.ID != "pl-1" || first.Name != "Deep Focus" {
		t.Errorf("unexpected first playlist: %+v", first)
	}
	if first.Owner != "Ada" || first.TrackCount != 12 || !first.Collaborative {
		t.Errorf("unexpected first playlist metadata: %+v", first)
	}
	if first.ImageURL != "https://img.example/cover.jpg" {
		t.Errorf("want cover image, got %q", first.ImageURL)
	}
	if !first.IsOwned {
		t.Error("want owned flag for playlist owned by the connected user")
	}
	if page.Items[1].IsOwned {
		t.Error("want not-owned for a playlist owned by someone else")
	}
	if page.Items[1].TrackCount != 3 {
		t.Errorf("want legacy tracks.total parsed as 3, got %d", page.Items[1].TrackCount)
	}
	if !page.Items[0].Browseable {
		t.Error("want browseable when Spotify returns the items field")
	}
	if page.Items[1].Browseable {
		t.Error("want not browseable when the items field is absent")
	}

	if page.Next == nil || *page.Next != 50 {
		t.Errorf("want next offset 50, got %v", page.Next)
	}
}

func TestListPlaylistsHasNoNextPageWhenExhausted(t *testing.T) {
	client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"items": []any{}, "next": nil})
	})

	page, err := client.ListPlaylists(context.Background(), "access-token", "sp-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if page.Next != nil {
		t.Errorf("want no next page, got %v", *page.Next)
	}
}

func TestListLikedTracksMapsSavedTracks(t *testing.T) {
	client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/me/tracks" {
			t.Errorf("want /v1/me/tracks, got %s", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{
			"items": []any{
				map[string]any{
					"added_at": "2026-01-01T00:00:00Z",
					"track": map[string]any{
						"id":          "tr-1",
						"name":        "Nightcall",
						"duration_ms": 258000,
						"artists":     []any{map[string]any{"name": "Kavinsky"}, map[string]any{"name": "Lovefoxxx"}},
						"album": map[string]any{
							"name":   "OutRun",
							"images": []any{map[string]any{"url": "https://img.example/outrun.jpg"}},
						},
						"external_urls": map[string]any{"spotify": "https://open.spotify.com/track/tr-1"},
					},
				},
			},
			"next": "",
		})
	})

	page, err := client.ListLikedTracks(context.Background(), "access-token", 0, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("want 1 track, got %d", len(page.Items))
	}
	track := page.Items[0]
	if track.ID != "tr-1" || track.Title != "Nightcall" || track.Album != "OutRun" {
		t.Errorf("unexpected track: %+v", track)
	}
	if len(track.Artists) != 2 || track.Artists[0] != "Kavinsky" {
		t.Errorf("want mapped artists, got %v", track.Artists)
	}
	if track.DurationMS != 258000 {
		t.Errorf("want duration 258000, got %d", track.DurationMS)
	}
	if track.ImageURL != "https://img.example/outrun.jpg" {
		t.Errorf("want album image, got %q", track.ImageURL)
	}
	if page.Next != nil {
		t.Error("want no next page when spotify returns no next url")
	}
}

func TestListPlaylistTracksTargetsPlaylist(t *testing.T) {
	client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/playlists/pl-9/items" {
			t.Errorf("want playlist items path, got %s", r.URL.Path)
		}
		fields := r.URL.Query().Get("fields")
		if fields == "" {
			t.Errorf("want fields query parameter to be set")
		}
		const trackSubtree = "(id,name,duration_ms,artists(name),album(name,images(url,width,height)),external_urls(spotify))"
		for _, want := range []string{"next", "items(", "item" + trackSubtree, "track" + trackSubtree} {
			if !strings.Contains(fields, want) {
				t.Errorf("fields query %q missing %q", fields, want)
			}
		}
		writeJSON(t, w, map[string]any{
			"items": []any{
				map[string]any{
					"item": map[string]any{
						"id":            "tr-9",
						"name":          "Resonance",
						"duration_ms":   200000,
						"artists":       []any{map[string]any{"name": "HOME"}},
						"album":         map[string]any{"name": "Odyssey", "images": []any{}},
						"external_urls": map[string]any{"spotify": "https://open.spotify.com/track/tr-9"},
					},
				},
			},
		})
	})

	page, err := client.ListPlaylistTracks(context.Background(), "access-token", "pl-9", 0, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Title != "Resonance" {
		t.Fatalf("unexpected tracks: %+v", page.Items)
	}
}

func TestRequestErrorsCarryUpstreamStatus(t *testing.T) {
	client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		writeJSON(t, w, map[string]any{"error": map[string]any{"status": 403, "message": "Forbidden"}})
	})

	_, err := client.ListPlaylistTracks(context.Background(), "access-token", "pl-1", 0, 100)

	var apiErr *domain.SpotifyAPIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *domain.SpotifyAPIError, got %v", err)
	}
	if apiErr.StatusCode != http.StatusForbidden {
		t.Errorf("want status 403, got %d", apiErr.StatusCode)
	}
}

func TestRefreshAccessTokenSendsRefreshGrant(t *testing.T) {
	client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/token" {
			t.Errorf("want /api/token, got %s", r.URL.Path)
		}
		id, secret, ok := r.BasicAuth()
		if !ok || id != "client-id" || secret != "client-secret" {
			t.Errorf("want client basic auth, got id=%q secret=%q ok=%v", id, secret, ok)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "grant_type=refresh_token") {
			t.Errorf("want refresh_token grant, got %s", body)
		}
		if !strings.Contains(string(body), "refresh_token=stored-refresh") {
			t.Errorf("want stored refresh token, got %s", body)
		}
		writeJSON(t, w, map[string]any{"access_token": "fresh-access", "expires_in": 3600})
	})

	before := time.Now()
	tokens, err := client.RefreshAccessToken(context.Background(), "stored-refresh")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tokens.AccessToken != "fresh-access" {
		t.Errorf("want fresh-access, got %q", tokens.AccessToken)
	}
	if tokens.Expiry.Before(before.Add(time.Hour - time.Minute)) {
		t.Errorf("want expiry about an hour out, got %v", tokens.Expiry)
	}
}

func TestRefreshAccessTokenReportsReconnectOnInvalidGrant(t *testing.T) {
	client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(t, w, map[string]any{"error": "invalid_grant"})
	})

	_, err := client.RefreshAccessToken(context.Background(), "revoked")
	if !errors.Is(err, domain.ErrSpotifyReconnectRequired) {
		t.Fatalf("want ErrSpotifyReconnectRequired, got %v", err)
	}
}

func TestCoverArtSelectionAcrossEndpoints(t *testing.T) {
	cases := []struct {
		name    string
		images  []any
		wantURL string
	}{
		{
			name: "standard descending 640 300 64 picks 300",
			images: []any{
				map[string]any{"url": "https://img.example/640.jpg", "width": 640, "height": 640},
				map[string]any{"url": "https://img.example/300.jpg", "width": 300, "height": 300},
				map[string]any{"url": "https://img.example/64.jpg", "width": 64, "height": 64},
			},
			wantURL: "https://img.example/300.jpg",
		},
		{
			name: "unsorted image list picks smallest at or above target",
			images: []any{
				map[string]any{"url": "https://img.example/64.jpg", "width": 64, "height": 64},
				map[string]any{"url": "https://img.example/640.jpg", "width": 640, "height": 640},
				map[string]any{"url": "https://img.example/300.jpg", "width": 300, "height": 300},
			},
			wantURL: "https://img.example/300.jpg",
		},
		{
			name: "all small images falls back to largest width",
			images: []any{
				map[string]any{"url": "https://img.example/64.jpg", "width": 64, "height": 64},
				map[string]any{"url": "https://img.example/120.jpg", "width": 120, "height": 120},
				map[string]any{"url": "https://img.example/96.jpg", "width": 96, "height": 96},
			},
			wantURL: "https://img.example/120.jpg",
		},
		{
			name: "zero and null widths fall back to first non-empty url",
			images: []any{
				map[string]any{"url": "", "width": 0, "height": 0},
				map[string]any{"url": "https://img.example/custom-first.jpg", "width": nil, "height": nil},
				map[string]any{"url": "https://img.example/custom-second.jpg", "width": 0, "height": 0},
			},
			wantURL: "https://img.example/custom-first.jpg",
		},
		{
			name:    "empty image slice returns empty string",
			images:  []any{},
			wantURL: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trackPayload := map[string]any{
				"id":          "tr-1",
				"name":        "Nightcall",
				"duration_ms": 258000,
				"artists":     []any{map[string]any{"name": "Kavinsky"}},
				"album": map[string]any{
					"name":   "OutRun",
					"images": tc.images,
				},
				"external_urls": map[string]any{"spotify": "https://open.spotify.com/track/tr-1"},
			}

			client := newTestSpotify(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/token":
					writeJSON(t, w, map[string]any{"access_token": "app-token", "expires_in": 3600})
				case "/v1/playlists/pl-1/items":
					writeJSON(t, w, map[string]any{
						"items": []any{map[string]any{"item": trackPayload}},
					})
				case "/v1/me/tracks":
					if got := r.URL.Query().Get("fields"); got != "" {
						t.Errorf("/me/tracks must not send fields param, got %q", got)
					}
					writeJSON(t, w, map[string]any{
						"items": []any{map[string]any{"track": trackPayload}},
					})
				case "/v1/me/playlists":
					if got := r.URL.Query().Get("fields"); got != "" {
						t.Errorf("/me/playlists must not send fields param, got %q", got)
					}
					writeJSON(t, w, map[string]any{
						"items": []any{
							map[string]any{
								"id":            "pl-1",
								"name":          "Focus",
								"owner":         map[string]any{"id": "u-1", "display_name": "Ada"},
								"items":         map[string]any{"total": 1},
								"images":        tc.images,
								"external_urls": map[string]any{"spotify": "https://open.spotify.com/playlist/pl-1"},
							},
						},
					})
				case "/v1/tracks/tr-1":
					writeJSON(t, w, trackPayload)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			})

			ctx := context.Background()

			plTracks, err := client.ListPlaylistTracks(ctx, "access-token", "pl-1", 0, 100)
			if err != nil {
				t.Fatalf("ListPlaylistTracks: %v", err)
			}
			if got := plTracks.Items[0].ImageURL; got != tc.wantURL {
				t.Errorf("ListPlaylistTracks ImageURL = %q, want %q", got, tc.wantURL)
			}

			liked, err := client.ListLikedTracks(ctx, "access-token", 0, 100)
			if err != nil {
				t.Fatalf("ListLikedTracks: %v", err)
			}
			if got := liked.Items[0].ImageURL; got != tc.wantURL {
				t.Errorf("ListLikedTracks ImageURL = %q, want %q", got, tc.wantURL)
			}

			playlists, err := client.ListPlaylists(ctx, "access-token", "u-1", 0, 50)
			if err != nil {
				t.Fatalf("ListPlaylists: %v", err)
			}
			if got := playlists.Items[0].ImageURL; got != tc.wantURL {
				t.Errorf("ListPlaylists ImageURL = %q, want %q", got, tc.wantURL)
			}

			track, err := client.GetTrack(ctx, "tr-1")
			if err != nil {
				t.Fatalf("GetTrack: %v", err)
			}
			if got := track.ImageURL; got != tc.wantURL {
				t.Errorf("GetTrack ImageURL = %q, want %q", got, tc.wantURL)
			}
		})
	}
}

func buildPlaylistTracksBenchmarkPayload(b *testing.B, count int, filtered bool) []byte {
	b.Helper()

	// Realistic 185-element available_markets list returned by unfiltered Spotify Web API.
	markets := make([]string, 185)
	for i := range markets {
		markets[i] = fmt.Sprintf("%c%c", 'A'+(i/26), 'A'+(i%26))
	}

	items := make([]any, count)
	for i := range count {
		trackID := fmt.Sprintf("track-%03d", i)
		albumImages := []any{
			map[string]any{"url": fmt.Sprintf("https://i.scdn.co/image/%s-640", trackID), "width": 640, "height": 640},
			map[string]any{"url": fmt.Sprintf("https://i.scdn.co/image/%s-300", trackID), "width": 300, "height": 300},
			map[string]any{"url": fmt.Sprintf("https://i.scdn.co/image/%s-64", trackID), "width": 64, "height": 64},
		}

		if filtered {
			items[i] = map[string]any{
				"item": map[string]any{
					"id":          trackID,
					"name":        fmt.Sprintf("Track Title %d", i),
					"duration_ms": 215000 + i*1000,
					"artists":     []any{map[string]any{"name": fmt.Sprintf("Artist %d", i)}},
					"album": map[string]any{
						"name":   fmt.Sprintf("Album %d", i),
						"images": albumImages,
					},
					"external_urls": map[string]any{"spotify": "https://open.spotify.com/track/" + trackID},
				},
			}
			continue
		}

		items[i] = map[string]any{
			"added_at": "2026-02-15T12:00:00Z",
			"added_by": map[string]any{
				"external_urls": map[string]any{"spotify": "https://open.spotify.com/user/testuser"},
				"href":          "https://api.spotify.com/v1/users/testuser",
				"id":            "testuser",
				"type":          "user",
				"uri":           "spotify:user:testuser",
			},
			"is_local":        false,
			"primary_color":   nil,
			"video_thumbnail": map[string]any{"url": nil},
			"item": map[string]any{
				"id":                trackID,
				"name":              fmt.Sprintf("Track Title %d", i),
				"duration_ms":       215000 + i*1000,
				"explicit":          false,
				"disc_number":       1,
				"track_number":      i + 1,
				"popularity":        72,
				"is_local":          false,
				"preview_url":       nil,
				"type":              "track",
				"uri":               "spotify:track:" + trackID,
				"href":              "https://api.spotify.com/v1/tracks/" + trackID,
				"available_markets": markets,
				"external_ids":      map[string]any{"isrc": fmt.Sprintf("USRC1760%04d", i)},
				"external_urls":     map[string]any{"spotify": "https://open.spotify.com/track/" + trackID},
				"artists": []any{
					map[string]any{
						"id":            fmt.Sprintf("artist-%03d", i),
						"name":          fmt.Sprintf("Artist %d", i),
						"type":          "artist",
						"uri":           fmt.Sprintf("spotify:artist:artist-%03d", i),
						"href":          fmt.Sprintf("https://api.spotify.com/v1/artists/artist-%03d", i),
						"external_urls": map[string]any{"spotify": fmt.Sprintf("https://open.spotify.com/artist/artist-%03d", i)},
					},
				},
				"album": map[string]any{
					"id":                     fmt.Sprintf("album-%03d", i),
					"name":                   fmt.Sprintf("Album %d", i),
					"album_type":             "album",
					"release_date":           "2024-05-01",
					"release_date_precision": "day",
					"total_tracks":           12,
					"type":                   "album",
					"uri":                    fmt.Sprintf("spotify:album:album-%03d", i),
					"href":                   fmt.Sprintf("https://api.spotify.com/v1/albums/album-%03d", i),
					"available_markets":      markets,
					"images":                 albumImages,
					"external_urls":          map[string]any{"spotify": fmt.Sprintf("https://open.spotify.com/album/album-%03d", i)},
					"artists": []any{
						map[string]any{
							"id":            fmt.Sprintf("artist-%03d", i),
							"name":          fmt.Sprintf("Artist %d", i),
							"type":          "artist",
							"uri":           fmt.Sprintf("spotify:artist:artist-%03d", i),
							"href":          fmt.Sprintf("https://api.spotify.com/v1/artists/artist-%03d", i),
							"external_urls": map[string]any{"spotify": fmt.Sprintf("https://open.spotify.com/artist/artist-%03d", i)},
						},
					},
				},
			},
		}
	}

	raw, err := json.Marshal(map[string]any{
		"items": items,
		"next":  "https://api.spotify.com/v1/playlists/pl-bench/items?offset=100&limit=100",
	})
	if err != nil {
		b.Fatalf("marshal benchmark payload: %v", err)
	}
	return raw
}

func BenchmarkListPlaylistTracks(b *testing.B) {
	unfilteredPayload := buildPlaylistTracksBenchmarkPayload(b, 100, false)
	filteredPayload := buildPlaylistTracksBenchmarkPayload(b, 100, true)

	cases := []struct {
		name    string
		payload []byte
	}{
		{name: "unfiltered_100_tracks", payload: unfilteredPayload},
		{name: "filtered_100_tracks", payload: filteredPayload},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(tc.payload)
			}))
			defer srv.Close()

			client := spotify.New("client-id", "client-secret", "http://localhost/cb", spotify.WithEndpoints(srv.URL, srv.URL+"/v1"))
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				page, err := client.ListPlaylistTracks(ctx, "access-token", "pl-bench", 0, 100)
				if err != nil {
					b.Fatalf("ListPlaylistTracks: %v", err)
				}
				if len(page.Items) != 100 {
					b.Fatalf("want 100 tracks, got %d", len(page.Items))
				}
			}
			b.ReportMetric(float64(len(tc.payload)), "payload_bytes")
		})
	}
}

package services_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"fiber_test/internal/adapters/outbound/spotify"
	"fiber_test/internal/adapters/outbound/youtube"
	"fiber_test/internal/application/services"
)

type fakeCandidateResolver struct {
	candidates []services.Track
	coverURL   string
	err        error
	gotURL     string
	gotLimit   int
}

func (f *fakeCandidateResolver) SpotifyYouTubeOptionsWithLimit(ctx context.Context, spotifyURL string, limit int) ([]services.Track, string, error) {
	f.gotURL = spotifyURL
	f.gotLimit = limit
	return f.candidates, f.coverURL, f.err
}

type fakePlaybackStarter struct {
	result   *services.PlaybackResult
	err      error
	gotGuild string
	gotTrack *services.Track
	gotCover string
	calls    int
}

func (f *fakePlaybackStarter) PlayTrack(ctx context.Context, guildID string, track *services.Track, coverURL string) (*services.PlaybackResult, error) {
	f.calls++
	f.gotGuild, f.gotTrack, f.gotCover = guildID, track, coverURL
	return f.result, f.err
}

func TestEnqueueSpotifyPlaysBestYouTubeMatchWithSpotifyCover(t *testing.T) {
	resolver := &fakeCandidateResolver{
		candidates: []services.Track{
			{ID: "vid-1", Title: "First match", Artist: "Kavinsky", Duration: 258, Source: "youtube", URL: "https://youtube.com/watch?v=first"},
			{ID: "vid-2", Title: "Second match", Artist: "Kavinsky", Duration: 292, Source: "youtube", URL: "https://youtube.com/watch?v=second"},
		},
		coverURL: "https://i.scdn.co/image/cover",
	}
	starter := &fakePlaybackStarter{result: &services.PlaybackResult{
		Track:    &services.Track{Title: "First match"},
		Started:  true,
		Position: 1,
	}}
	svc := services.NewWebPlaybackService(resolver, starter)

	result, err := svc.EnqueueSpotify(context.Background(), "guild-1", "https://open.spotify.com/track/abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Track.Title != "First match" || !result.Started {
		t.Errorf("unexpected result: %+v", result)
	}
	if resolver.gotURL != "https://open.spotify.com/track/abc" {
		t.Errorf("want spotify url forwarded, got %q", resolver.gotURL)
	}
	if resolver.gotLimit != 1 {
		t.Errorf("want web search limit 1, got %d", resolver.gotLimit)
	}
	if starter.gotGuild != "guild-1" {
		t.Errorf("want guild forwarded, got %q", starter.gotGuild)
	}
	if starter.gotTrack == nil || starter.gotTrack.ID != "vid-1" || starter.gotTrack.Title != "First match" || starter.gotTrack.URL != "https://youtube.com/watch?v=first" {
		t.Errorf("want resolved best match track forwarded directly, got %+v", starter.gotTrack)
	}
	if starter.gotCover != "https://i.scdn.co/image/cover" {
		t.Errorf("want spotify cover forwarded, got %q", starter.gotCover)
	}
}

func TestEnqueueSpotifyFailsWhenNoCandidateMatches(t *testing.T) {
	starter := &fakePlaybackStarter{}
	svc := services.NewWebPlaybackService(&fakeCandidateResolver{}, starter)

	_, err := svc.EnqueueSpotify(context.Background(), "guild-1", "https://open.spotify.com/track/abc")
	if !errors.Is(err, services.ErrNoPlayableMatch) {
		t.Fatalf("want ErrNoPlayableMatch, got %v", err)
	}
	if starter.calls != 0 {
		t.Error("playback must not be started without a candidate")
	}
}

func TestEnqueueSpotifyReturnsResolverErrors(t *testing.T) {
	want := errors.New("spotify lookup failed")
	svc := services.NewWebPlaybackService(&fakeCandidateResolver{err: want}, &fakePlaybackStarter{})

	_, err := svc.EnqueueSpotify(context.Background(), "guild-1", "https://open.spotify.com/track/abc")
	if !errors.Is(err, want) {
		t.Fatalf("want wrapped resolver error, got %v", err)
	}
}

func TestSpotifyToPlaybackWiringExecutesSingleYTDLPMetadataCommand(t *testing.T) {
	t.Run("web playback uses ytsearch1 and never invokes YouTube.Resolve", func(t *testing.T) {
		var mu sync.Mutex
		var invocations [][]string

		ytRunner := func(ctx context.Context, args ...string) ([]byte, error) {
			mu.Lock()
			invocations = append(invocations, append([]string(nil), args...))
			mu.Unlock()

			if !slices.Contains(args, "--flat-playlist") {
				return nil, fmt.Errorf("unexpected full yt-dlp resolve invocation: %v", args)
			}
			return json.Marshal(map[string]any{
				"entries": []any{
					map[string]any{
						"id":          "vid-1",
						"title":       "Nightcall (Official Audio)",
						"channel":     "Kavinsky",
						"duration":    258,
						"thumbnail":   "https://i.ytimg.com/vi/vid-1/hqdefault.jpg",
						"webpage_url": "https://www.youtube.com/watch?v=vid-1",
					},
				},
			})
		}

		resolver := newSpotifyResolver(t, ytRunner)
		provider := newFakeProvider()
		playback := services.NewMusicPlaybackService(&fakeQueue{}, resolver, &fakeStreamer{provider: provider})
		t.Cleanup(func() { playback.Disconnect(context.Background(), "guild-1") })
		playback.SetVoiceConn("guild-1", &fakeConn{})

		webPlayback := services.NewWebPlaybackService(resolver, playback)
		result, err := webPlayback.EnqueueSpotify(context.Background(), "guild-1", "https://open.spotify.com/track/tr-1")
		if err != nil {
			t.Fatalf("EnqueueSpotify() error = %v", err)
		}

		if len(invocations) != 1 {
			t.Fatalf("yt-dlp metadata invocations = %d (%v), want 1", len(invocations), invocations)
		}
		wantArgs := []string{"--no-playlist", "--flat-playlist", "-J", "ytsearch1:Kavinsky - Nightcall"}
		if !slices.Equal(invocations[0], wantArgs) {
			t.Fatalf("yt-dlp args = %v, want %v", invocations[0], wantArgs)
		}
		if !result.Started || result.Track.URL != "https://www.youtube.com/watch?v=vid-1" {
			t.Errorf("unexpected playback result: %+v", result)
		}
		if result.Track.Source != "spotify" || result.Track.ThumbnailURL != "https://i.scdn.co/outrun.jpg" {
			t.Errorf("expected spotify source and cover art, got %+v", result.Track)
		}
	})

	t.Run("discord selection uses ytsearch5 and never invokes YouTube.Resolve", func(t *testing.T) {
		var mu sync.Mutex
		var invocations [][]string

		ytRunner := func(ctx context.Context, args ...string) ([]byte, error) {
			mu.Lock()
			invocations = append(invocations, append([]string(nil), args...))
			mu.Unlock()

			if !slices.Contains(args, "--flat-playlist") {
				return nil, fmt.Errorf("unexpected full yt-dlp resolve invocation: %v", args)
			}
			return json.Marshal(map[string]any{
				"entries": []any{
					map[string]any{"id": "vid-1", "title": "Nightcall (Official Audio)", "channel": "Kavinsky", "duration": 258, "webpage_url": "https://www.youtube.com/watch?v=vid-1"},
					map[string]any{"id": "vid-2", "title": "Nightcall - Live", "channel": "Kavinsky TV", "duration": 292, "webpage_url": "https://www.youtube.com/watch?v=vid-2"},
				},
			})
		}

		resolver := newSpotifyResolver(t, ytRunner)
		provider := newFakeProvider()
		playback := services.NewMusicPlaybackService(&fakeQueue{}, resolver, &fakeStreamer{provider: provider})
		t.Cleanup(func() { playback.Disconnect(context.Background(), "guild-1") })
		playback.SetVoiceConn("guild-1", &fakeConn{})

		candidates, coverURL, err := resolver.SpotifyYouTubeOptions(context.Background(), "https://open.spotify.com/track/tr-1")
		if err != nil {
			t.Fatalf("SpotifyYouTubeOptions() error = %v", err)
		}
		chosen := candidates[1]
		result, err := playback.PlayTrack(context.Background(), "guild-1", &chosen, coverURL)
		if err != nil {
			t.Fatalf("PlayTrack() error = %v", err)
		}

		if len(invocations) != 1 {
			t.Fatalf("yt-dlp metadata invocations = %d (%v), want 1", len(invocations), invocations)
		}
		wantArgs := []string{"--no-playlist", "--flat-playlist", "-J", "ytsearch5:Kavinsky - Nightcall"}
		if !slices.Equal(invocations[0], wantArgs) {
			t.Fatalf("yt-dlp args = %v, want %v", invocations[0], wantArgs)
		}
		if !result.Started || result.Track.URL != "https://www.youtube.com/watch?v=vid-2" {
			t.Errorf("unexpected playback result: %+v", result)
		}
		if result.Track.Source != "spotify" || result.Track.ThumbnailURL != "https://i.scdn.co/outrun.jpg" {
			t.Errorf("expected spotify source and cover art, got %+v", result.Track)
		}
	})
}

func BenchmarkSpotifyPlayback(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/token":
			writeJSON(w, map[string]any{"access_token": "app-token", "expires_in": 3600})
		case "/v1/tracks/tr-1":
			writeJSON(w, map[string]any{
				"id": "tr-1", "name": "Nightcall", "duration_ms": 258000,
				"artists":       []any{map[string]any{"name": "Kavinsky"}},
				"album":         map[string]any{"name": "OutRun", "images": []any{map[string]any{"url": "https://i.scdn.co/outrun.jpg"}}},
				"external_urls": map[string]any{"spotify": "https://open.spotify.com/track/tr-1"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	b.Cleanup(srv.Close)

	fiveEntries, _ := json.Marshal(map[string]any{
		"entries": []any{
			map[string]any{"id": "vid-1", "title": "Nightcall (Official Audio)", "channel": "Kavinsky", "duration": 258, "webpage_url": "https://www.youtube.com/watch?v=vid-1"},
			map[string]any{"id": "vid-2", "title": "Nightcall - Live", "channel": "Kavinsky TV", "duration": 292, "webpage_url": "https://www.youtube.com/watch?v=vid-2"},
			map[string]any{"id": "vid-3", "title": "Nightcall Remix", "channel": "Synthwave", "duration": 270, "webpage_url": "https://www.youtube.com/watch?v=vid-3"},
			map[string]any{"id": "vid-4", "title": "Nightcall Instrumental", "channel": "Beats", "duration": 255, "webpage_url": "https://www.youtube.com/watch?v=vid-4"},
			map[string]any{"id": "vid-5", "title": "Nightcall Slowed", "channel": "Reverb", "duration": 310, "webpage_url": "https://www.youtube.com/watch?v=vid-5"},
		},
	})
	oneEntry, _ := json.Marshal(map[string]any{
		"entries": []any{
			map[string]any{"id": "vid-1", "title": "Nightcall (Official Audio)", "channel": "Kavinsky", "duration": 258, "webpage_url": "https://www.youtube.com/watch?v=vid-1"},
		},
	})
	fullResolve, _ := json.Marshal(map[string]any{
		"id": "vid-1", "title": "Nightcall (Official Audio)", "channel": "Kavinsky", "duration": 258, "webpage_url": "https://www.youtube.com/watch?v=vid-1",
	})

	newRunner := func(ytdlpCalls, candidatesRequested *int) func(context.Context, ...string) ([]byte, error) {
		return func(ctx context.Context, args ...string) ([]byte, error) {
			*ytdlpCalls++
			if len(args) == 4 && args[1] == "--flat-playlist" {
				if strings.HasPrefix(args[3], "ytsearch1:") {
					*candidatesRequested += 1
					return oneEntry, nil
				}
				*candidatesRequested += 5
				return fiveEntries, nil
			}
			return fullResolve, nil
		}
	}

	b.Run("Baseline_Search5AndResolve", func(b *testing.B) {
		var ytdlpCalls, candidatesRequested int
		sp := spotify.New("client-id", "client-secret", "http://localhost/cb", spotify.WithEndpoints(srv.URL, srv.URL+"/v1"))
		yt := youtube.New(youtube.WithRunner(newRunner(&ytdlpCalls, &candidatesRequested)))
		resolver := services.NewTrackResolverService(yt, sp, nil)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			playback := services.NewMusicPlaybackService(&fakeQueue{}, resolver, &fakeStreamer{provider: newFakeProvider()})
			playback.SetVoiceConn("guild-1", &fakeConn{})
			candidates, coverURL, err := resolver.SpotifyYouTubeOptions(context.Background(), "https://open.spotify.com/track/tr-1")
			if err != nil {
				b.Fatalf("SpotifyYouTubeOptions() error = %v", err)
			}
			if _, err := playback.PlayWithCover(context.Background(), "guild-1", candidates[0].URL, coverURL); err != nil {
				b.Fatalf("PlayWithCover() error = %v", err)
			}
			playback.Disconnect(context.Background(), "guild-1")
		}
		b.StopTimer()
		b.ReportMetric(float64(ytdlpCalls)/float64(b.N), "ytdlp-calls/op")
		b.ReportMetric(float64(candidatesRequested)/float64(b.N), "candidates/op")
	})

	b.Run("PostFix_WebSearch1AndPlayTrack", func(b *testing.B) {
		var ytdlpCalls, candidatesRequested int
		sp := spotify.New("client-id", "client-secret", "http://localhost/cb", spotify.WithEndpoints(srv.URL, srv.URL+"/v1"))
		yt := youtube.New(youtube.WithRunner(newRunner(&ytdlpCalls, &candidatesRequested)))
		resolver := services.NewTrackResolverService(yt, sp, nil)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			playback := services.NewMusicPlaybackService(&fakeQueue{}, resolver, &fakeStreamer{provider: newFakeProvider()})
			playback.SetVoiceConn("guild-1", &fakeConn{})
			webPlayback := services.NewWebPlaybackService(resolver, playback)
			if _, err := webPlayback.EnqueueSpotify(context.Background(), "guild-1", "https://open.spotify.com/track/tr-1"); err != nil {
				b.Fatalf("EnqueueSpotify() error = %v", err)
			}
			playback.Disconnect(context.Background(), "guild-1")
		}
		b.StopTimer()
		b.ReportMetric(float64(ytdlpCalls)/float64(b.N), "ytdlp-calls/op")
		b.ReportMetric(float64(candidatesRequested)/float64(b.N), "candidates/op")
	})

	b.Run("PostFix_DiscordSearch5AndPlayTrack", func(b *testing.B) {
		var ytdlpCalls, candidatesRequested int
		sp := spotify.New("client-id", "client-secret", "http://localhost/cb", spotify.WithEndpoints(srv.URL, srv.URL+"/v1"))
		yt := youtube.New(youtube.WithRunner(newRunner(&ytdlpCalls, &candidatesRequested)))
		resolver := services.NewTrackResolverService(yt, sp, nil)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			playback := services.NewMusicPlaybackService(&fakeQueue{}, resolver, &fakeStreamer{provider: newFakeProvider()})
			playback.SetVoiceConn("guild-1", &fakeConn{})
			candidates, coverURL, err := resolver.SpotifyYouTubeOptions(context.Background(), "https://open.spotify.com/track/tr-1")
			if err != nil {
				b.Fatalf("SpotifyYouTubeOptions() error = %v", err)
			}
			chosen := candidates[0]
			if _, err := playback.PlayTrack(context.Background(), "guild-1", &chosen, coverURL); err != nil {
				b.Fatalf("PlayTrack() error = %v", err)
			}
			playback.Disconnect(context.Background(), "guild-1")
		}
		b.StopTimer()
		b.ReportMetric(float64(ytdlpCalls)/float64(b.N), "ytdlp-calls/op")
		b.ReportMetric(float64(candidatesRequested)/float64(b.N), "candidates/op")
	})
}

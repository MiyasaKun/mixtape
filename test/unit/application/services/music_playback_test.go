package services_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"fiber_test/internal/application/ports"
	"fiber_test/internal/application/services"
)

type fakeQueue struct {
	mu       sync.Mutex
	queue    services.Queue
	saveCall int
}

func (q *fakeQueue) GetQueue(context.Context, string) (*services.Queue, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.queue.GuildID == "" {
		return nil, nil
	}
	return &q.queue, nil
}

func (q *fakeQueue) AddToQueue(_ context.Context, guildID string, track *services.Track) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.queue.GuildID == "" {
		q.queue.GuildID = guildID
	}
	q.queue.Tracks = append(q.queue.Tracks, track)
	return nil
}

func (q *fakeQueue) SaveQueue(_ context.Context, queue *services.Queue) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.queue = *queue
	q.saveCall++
	return nil
}

type fakeResolver struct {
	track *services.Track
	calls int
}

func (r *fakeResolver) Resolve(context.Context, string) (*services.Track, error) {
	r.calls++
	return r.track, nil
}

type fakeStreamer struct {
	provider *fakeProvider
}

func (s *fakeStreamer) Stream(context.Context, string) (ports.FrameProvider, error) {
	return s.provider, nil
}

type fakeProvider struct {
	done chan struct{}
	once sync.Once
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{done: make(chan struct{})}
}

func (p *fakeProvider) ProvideFrame() ([]byte, error) {
	return []byte{1}, nil
}

func (p *fakeProvider) Done() <-chan struct{} {
	return p.done
}

func (p *fakeProvider) Close() {
	p.once.Do(func() { close(p.done) })
}

type fakeConn struct {
	mu        sync.Mutex
	providers []ports.FrameProvider
	closed    bool
}

func (c *fakeConn) SetFrameProvider(provider ports.FrameProvider) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.providers = append(c.providers, provider)
}

// lastProvider returns the most recently handed-off frame provider.
func (c *fakeConn) lastProvider() ports.FrameProvider {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.providers) == 0 {
		return nil
	}
	return c.providers[len(c.providers)-1]
}

func (c *fakeConn) Close(context.Context) {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

func TestPlaybackStartsAndAdvancesWhenProviderEnds(t *testing.T) {
	provider := newFakeProvider()
	queue := &fakeQueue{}
	conn := &fakeConn{}
	track := &services.Track{ID: "track-1", Title: "Test track", URL: "https://example.test/track"}
	playback := services.NewMusicPlaybackService(
		queue,
		&fakeResolver{track: track},
		&fakeStreamer{provider: provider},
	)
	t.Cleanup(func() { playback.Disconnect(context.Background(), "guild-1") })
	playback.SetVoiceConn("guild-1", conn)

	result, err := playback.Play(context.Background(), "guild-1", "test query")
	if err != nil {
		t.Fatalf("Play() error = %v", err)
	}
	if !result.Started {
		t.Fatal("Play() did not report playback as started")
	}

	if current, err := playback.GetCurrentTrack(context.Background(), "guild-1"); err != nil || current != track {
		t.Fatalf("current track = %v, error = %v", current, err)
	}
	if queue.saveCall != 1 || len(queue.queue.Tracks) != 0 {
		t.Fatalf("queue was not consumed on start: saves=%d tracks=%d", queue.saveCall, len(queue.queue.Tracks))
	}

	provider.Close()
	waitFor(t, func() bool {
		current, _ := playback.GetCurrentTrack(context.Background(), "guild-1")
		return current == nil
	})
}

func TestDisconnectStopsProviderAndConnection(t *testing.T) {
	provider := newFakeProvider()
	conn := &fakeConn{}
	playback := services.NewMusicPlaybackService(
		&fakeQueue{},
		&fakeResolver{track: &services.Track{Title: "Test track"}},
		&fakeStreamer{provider: provider},
	)
	playback.SetVoiceConn("guild-1", conn)

	if _, err := playback.Play(context.Background(), "guild-1", "test query"); err != nil {
		t.Fatalf("Play() error = %v", err)
	}

	playback.Disconnect(context.Background(), "guild-1")

	select {
	case <-provider.done:
	case <-time.After(time.Second):
		t.Fatal("Disconnect() did not stop the provider")
	}

	conn.mu.Lock()
	closed := conn.closed
	conn.mu.Unlock()
	if !closed {
		t.Fatal("Disconnect() did not close the connection")
	}
}

func TestPlayTrackEnqueuesWithCoverAndSkipsResolver(t *testing.T) {
	provider := newFakeProvider()
	queue := &fakeQueue{}
	conn := &fakeConn{}
	resolver := &fakeResolver{track: &services.Track{Title: "should not be resolved"}}
	metrics := newStubMetrics()
	playback := services.NewMusicPlaybackService(
		queue,
		resolver,
		&fakeStreamer{provider: provider},
		services.Telemetry{Metrics: metrics},
	)
	t.Cleanup(func() { playback.Disconnect(context.Background(), "guild-1") })
	playback.SetVoiceConn("guild-1", conn)

	original := &services.Track{
		ID:           "vid-1",
		Title:        "Nightcall",
		Artist:       "Kavinsky",
		Duration:     258,
		Source:       "youtube",
		URL:          "https://www.youtube.com/watch?v=vid-1",
		ThumbnailURL: "https://i.ytimg.com/vi/vid-1/hqdefault.jpg",
	}
	cover := "https://i.scdn.co/outrun.jpg"

	result, err := playback.PlayTrack(context.Background(), "guild-1", original, cover)
	if err != nil {
		t.Fatalf("PlayTrack() error = %v", err)
	}
	if !result.Started {
		t.Fatal("PlayTrack() did not report playback as started when idle")
	}
	if result.Position != 1 {
		t.Errorf("result.Position = %d, want 1", result.Position)
	}
	if result.Track.ThumbnailURL != cover {
		t.Errorf("result.Track.ThumbnailURL = %q, want %q", result.Track.ThumbnailURL, cover)
	}
	if result.Track.Source != "spotify" {
		t.Errorf("result.Track.Source = %q, want %q", result.Track.Source, "spotify")
	}
	if original.ThumbnailURL != "https://i.ytimg.com/vi/vid-1/hqdefault.jpg" || original.Source != "youtube" {
		t.Errorf("PlayTrack() mutated caller-provided track: %+v", original)
	}
	if resolver.calls != 0 {
		t.Fatalf("TrackResolver.Resolve() called %d times, want 0", resolver.calls)
	}

	metrics.mu.Lock()
	gotGuild, gotDepth := metrics.queueDepthGuild, metrics.queueDepth
	metrics.mu.Unlock()
	if gotGuild != "guild-1" || gotDepth != 1 {
		t.Errorf("QueueDepth = (%q, %d), want (guild-1, 1)", gotGuild, gotDepth)
	}

	current, err := playback.GetCurrentTrack(context.Background(), "guild-1")
	if err != nil || current == nil {
		t.Fatalf("GetCurrentTrack() = %v, %v", current, err)
	}
	if current.Source != "spotify" || current.ThumbnailURL != cover || current.URL != original.URL {
		t.Errorf("unexpected current track: %+v", current)
	}

	// Enqueueing while already playing should queue without restarting playback.
	second := &services.Track{
		ID:     "vid-2",
		Title:  "Odd Look",
		Source: "youtube",
		URL:    "https://www.youtube.com/watch?v=vid-2",
	}
	result2, err := playback.PlayTrack(context.Background(), "guild-1", second, "")
	if err != nil {
		t.Fatalf("second PlayTrack() error = %v", err)
	}
	if result2.Started {
		t.Error("second PlayTrack() should not report Started while already playing")
	}
	if result2.Track.Source != "youtube" {
		t.Errorf("empty cover should preserve Source, got %q", result2.Track.Source)
	}
	if resolver.calls != 0 {
		t.Fatalf("TrackResolver.Resolve() called %d times, want 0", resolver.calls)
	}
}

func TestPlayTrackReturnsErrVoiceNotConnectedWhenDisconnected(t *testing.T) {
	queue := &fakeQueue{}
	resolver := &fakeResolver{}
	metrics := newStubMetrics()
	playback := services.NewMusicPlaybackService(
		queue,
		resolver,
		&fakeStreamer{provider: newFakeProvider()},
		services.Telemetry{Metrics: metrics},
	)

	track := &services.Track{ID: "vid-1", Title: "Nightcall", URL: "https://www.youtube.com/watch?v=vid-1"}
	_, err := playback.PlayTrack(context.Background(), "guild-1", track, "https://i.scdn.co/outrun.jpg")
	if !errors.Is(err, services.ErrVoiceNotConnected) {
		t.Fatalf("PlayTrack() error = %v, want ErrVoiceNotConnected", err)
	}
	if resolver.calls != 0 {
		t.Errorf("TrackResolver.Resolve() called %d times, want 0", resolver.calls)
	}
	if len(queue.queue.Tracks) != 0 {
		t.Errorf("queue modified on disconnected PlayTrack(): %+v", queue.queue.Tracks)
	}
	metrics.mu.Lock()
	notConnected := metrics.playbackFailures["not_connected"]
	metrics.mu.Unlock()
	if notConnected != 1 {
		t.Errorf("PlaybackFailure(not_connected) = %d, want 1", notConnected)
	}
}

func TestPlayTrackRejectsNilOrEmptyURL(t *testing.T) {
	queue := &fakeQueue{}
	resolver := &fakeResolver{}
	playback := services.NewMusicPlaybackService(
		queue,
		resolver,
		&fakeStreamer{provider: newFakeProvider()},
	)
	t.Cleanup(func() { playback.Disconnect(context.Background(), "guild-1") })
	playback.SetVoiceConn("guild-1", &fakeConn{})

	cases := []struct {
		name  string
		track *services.Track
	}{
		{name: "nil track", track: nil},
		{name: "empty URL", track: &services.Track{ID: "vid-1", Title: "No URL"}},
		{name: "whitespace URL", track: &services.Track{ID: "vid-1", Title: "Blank URL", URL: "   "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := playback.PlayTrack(context.Background(), "guild-1", tc.track, "https://i.scdn.co/outrun.jpg")
			if !errors.Is(err, services.ErrInvalidTrack) {
				t.Fatalf("PlayTrack(%s) error = %v, want ErrInvalidTrack", tc.name, err)
			}
		})
	}
	if len(queue.queue.Tracks) != 0 {
		t.Fatalf("queue must remain unmodified for invalid tracks, got %+v", queue.queue.Tracks)
	}
	if resolver.calls != 0 {
		t.Fatalf("TrackResolver.Resolve() called %d times, want 0", resolver.calls)
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not met before timeout")
}

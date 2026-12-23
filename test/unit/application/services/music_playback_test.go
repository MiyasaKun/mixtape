package services_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiber_test/internal/application/ports"
	"fiber_test/internal/application/services"
)

type fakeQueue struct {
	mu       sync.Mutex
	queue    services.Queue
	getCall  int
	saveCall int
}

func (q *fakeQueue) GetQueue(context.Context, string) (*services.Queue, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.getCall++
	if q.queue.GuildID == "" {
		return nil, nil
	}
	return &q.queue, nil
}

func (q *fakeQueue) AddToQueue(_ context.Context, guildID string, track *services.Track) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.queue.GuildID == "" {
		q.queue.GuildID = guildID
	}
	q.queue.Tracks = append(q.queue.Tracks, track)
	return len(q.queue.Tracks), nil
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

func TestPlayDoesNotCallGetQueueBetweenAddToQueueAndAdvance(t *testing.T) {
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

	// Idle play: AddToQueue returns depth 1; only advance() should call GetQueue once.
	first, err := playback.Play(context.Background(), "guild-1", "query 1")
	if err != nil {
		t.Fatalf("first Play() error = %v", err)
	}
	if !first.Started || first.Position != 1 {
		t.Fatalf("first Play() = %+v, want Started=true Position=1", first)
	}
	if queue.getCall != 1 {
		t.Fatalf("idle Play() GetQueue calls = %d, want 1 (from advance only)", queue.getCall)
	}

	// Busy enqueue: guild is already playing, so advance() is not called and
	// Play() must not call GetQueue at all.
	second, err := playback.Play(context.Background(), "guild-1", "query 2")
	if err != nil {
		t.Fatalf("second Play() error = %v", err)
	}
	if second.Started || second.Position != 1 {
		t.Fatalf("second Play() = %+v, want Started=false Position=1", second)
	}
	if queue.getCall != 1 {
		t.Fatalf("busy Play() GetQueue calls = %d, want 1 (no extra GetQueue)", queue.getCall)
	}

	// Second busy enqueue: position must reflect the returned depth (2).
	third, err := playback.Play(context.Background(), "guild-1", "query 3")
	if err != nil {
		t.Fatalf("third Play() error = %v", err)
	}
	if third.Started || third.Position != 2 {
		t.Fatalf("third Play() = %+v, want Started=false Position=2", third)
	}
	if queue.getCall != 1 {
		t.Fatalf("third Play() GetQueue calls = %d, want 1 (no extra GetQueue)", queue.getCall)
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

type multiGuildQueue struct {
	mu     sync.Mutex
	queues map[string]*services.Queue
}

func newMultiGuildQueue() *multiGuildQueue {
	return &multiGuildQueue{queues: make(map[string]*services.Queue)}
}

func (q *multiGuildQueue) GetQueue(_ context.Context, guildID string) (*services.Queue, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	existing, ok := q.queues[guildID]
	if !ok {
		return nil, nil
	}
	cp := *existing
	cp.Tracks = append([]*services.Track(nil), existing.Tracks...)
	return &cp, nil
}

func (q *multiGuildQueue) AddToQueue(_ context.Context, guildID string, track *services.Track) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	existing, ok := q.queues[guildID]
	if !ok {
		existing = &services.Queue{GuildID: guildID}
		q.queues[guildID] = existing
	}
	existing.Tracks = append(existing.Tracks, track)
	return len(existing.Tracks), nil
}

func (q *multiGuildQueue) SaveQueue(_ context.Context, queue *services.Queue) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	cp := *queue
	cp.Tracks = append([]*services.Track(nil), queue.Tracks...)
	q.queues[queue.GuildID] = &cp
	return nil
}

type funcStreamer struct {
	stream func(ctx context.Context, url string) (ports.FrameProvider, error)
}

func (s *funcStreamer) Stream(ctx context.Context, url string) (ports.FrameProvider, error) {
	return s.stream(ctx, url)
}

type blockingProvider struct {
	done         chan struct{}
	doneOnce     sync.Once
	closeEntered chan struct{}
	enterOnce    sync.Once
	releaseClose chan struct{}
	releaseOnce  sync.Once
	closeDelay   time.Duration
	closeCount   atomic.Int32
}

func newBlockingProvider() *blockingProvider {
	return &blockingProvider{
		done:         make(chan struct{}),
		closeEntered: make(chan struct{}),
		releaseClose: make(chan struct{}),
	}
}

func newDelayedCloseProvider(delay time.Duration) *blockingProvider {
	return &blockingProvider{
		done:         make(chan struct{}),
		closeEntered: make(chan struct{}),
		closeDelay:   delay,
	}
}

func (p *blockingProvider) ProvideFrame() ([]byte, error) {
	return []byte{1}, nil
}

func (p *blockingProvider) Done() <-chan struct{} {
	return p.done
}

// finish closes Done() without invoking Close(), simulating natural EOF so
// the background auto-advance goroutine triggers advance().
func (p *blockingProvider) finish() {
	p.doneOnce.Do(func() { close(p.done) })
}

func (p *blockingProvider) release() {
	if p.releaseClose != nil {
		p.releaseOnce.Do(func() { close(p.releaseClose) })
	}
}

func (p *blockingProvider) Close() {
	p.closeCount.Add(1)
	p.enterOnce.Do(func() { close(p.closeEntered) })
	if p.closeDelay > 0 {
		time.Sleep(p.closeDelay)
	} else if p.releaseClose != nil {
		<-p.releaseClose
	}
	p.finish()
}

func assertCrossGuildOpsUnblocked(t *testing.T, playback *services.MusicPlaybackService, otherGuildID string, wantTrack *services.Track) {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		ctx := context.Background()
		track, err := playback.GetCurrentTrack(ctx, otherGuildID)
		if err != nil {
			done <- err
			return
		}
		if track != wantTrack {
			done <- context.DeadlineExceeded
			return
		}
		status, err := playback.GetPlaybackStatus(ctx, otherGuildID)
		if err != nil {
			done <- err
			return
		}
		if status == nil || status.Track != wantTrack {
			done <- context.DeadlineExceeded
			return
		}
		playback.Touch(otherGuildID)
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cross-guild operations failed: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("cross-guild GetCurrentTrack/GetPlaybackStatus/Touch blocked while provider.Close() was running")
	}
}

func TestSkipReleasesMutexBeforeClosingProvider(t *testing.T) {
	queue := newMultiGuildQueue()
	track1 := &services.Track{ID: "track-1", Title: "Guild 1 Track", URL: "https://example.test/g1"}
	track2 := &services.Track{ID: "track-2", Title: "Guild 2 Track", URL: "https://example.test/g2"}

	blocking := newBlockingProvider()
	otherProvider := newFakeProvider()

	var mu sync.Mutex
	providersByURL := map[string]ports.FrameProvider{
		track1.URL: blocking,
		track2.URL: otherProvider,
	}
	streamer := &funcStreamer{
		stream: func(_ context.Context, url string) (ports.FrameProvider, error) {
			mu.Lock()
			defer mu.Unlock()
			return providersByURL[url], nil
		},
	}

	resolverTrack := track1
	resolver := &funcResolver{resolve: func(context.Context, string) (*services.Track, error) {
		return resolverTrack, nil
	}}

	playback := services.NewMusicPlaybackService(queue, resolver, streamer)
	t.Cleanup(func() {
		blocking.release()
		playback.Disconnect(context.Background(), "guild-1")
		playback.Disconnect(context.Background(), "guild-2")
	})

	playback.SetVoiceConn("guild-1", &fakeConn{})
	playback.SetVoiceConn("guild-2", &fakeConn{})

	if _, err := playback.Play(context.Background(), "guild-1", "q1"); err != nil {
		t.Fatalf("Play(guild-1) error = %v", err)
	}
	resolverTrack = track2
	if _, err := playback.Play(context.Background(), "guild-2", "q2"); err != nil {
		t.Fatalf("Play(guild-2) error = %v", err)
	}

	skipErr := make(chan error, 1)
	go func() {
		skipErr <- playback.Skip(context.Background(), "guild-1")
	}()

	select {
	case <-blocking.closeEntered:
	case <-time.After(time.Second):
		t.Fatal("Skip() did not call provider.Close()")
	}

	assertCrossGuildOpsUnblocked(t, playback, "guild-2", track2)

	// Verify concurrent Disconnect does not close the detached provider a second time.
	disconnectDone := make(chan struct{})
	go func() {
		playback.Disconnect(context.Background(), "guild-1")
		close(disconnectDone)
	}()
	select {
	case <-disconnectDone:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Disconnect(guild-1) blocked while Skip was closing detached provider")
	}
	if got := blocking.closeCount.Load(); got != 1 {
		t.Fatalf("provider.Close() call count = %d, want 1", got)
	}

	// Unblock Skip's provider.Close() and wait for Skip to finish.
	blocking.release()
	select {
	case err := <-skipErr:
		if err != nil {
			t.Fatalf("Skip() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Skip() did not return after provider.Close() unblocked")
	}
}

func TestAdvanceReleasesMutexBeforeClosingOldProvider(t *testing.T) {
	queue := newMultiGuildQueue()
	track1 := &services.Track{ID: "track-1", Title: "Guild 1 Track 1", URL: "https://example.test/g1-1"}
	track2 := &services.Track{ID: "track-2", Title: "Guild 1 Track 2", URL: "https://example.test/g1-2"}
	otherTrack := &services.Track{ID: "track-3", Title: "Guild 2 Track", URL: "https://example.test/g2"}

	blocking := newBlockingProvider()
	nextProvider := newFakeProvider()
	otherProvider := newFakeProvider()

	providersByURL := map[string]ports.FrameProvider{
		track1.URL:     blocking,
		track2.URL:     nextProvider,
		otherTrack.URL: otherProvider,
	}
	streamer := &funcStreamer{
		stream: func(_ context.Context, url string) (ports.FrameProvider, error) {
			return providersByURL[url], nil
		},
	}

	var currentResolve *services.Track
	resolver := &funcResolver{resolve: func(context.Context, string) (*services.Track, error) {
		return currentResolve, nil
	}}

	playback := services.NewMusicPlaybackService(queue, resolver, streamer)
	t.Cleanup(func() {
		blocking.release()
		playback.Disconnect(context.Background(), "guild-1")
		playback.Disconnect(context.Background(), "guild-2")
	})

	conn1 := &fakeConn{}
	playback.SetVoiceConn("guild-1", conn1)
	playback.SetVoiceConn("guild-2", &fakeConn{})

	currentResolve = track1
	if _, err := playback.Play(context.Background(), "guild-1", "q1"); err != nil {
		t.Fatalf("Play(guild-1, track1) error = %v", err)
	}
	currentResolve = track2
	if _, err := playback.Play(context.Background(), "guild-1", "q2"); err != nil {
		t.Fatalf("Play(guild-1, track2) error = %v", err)
	}
	currentResolve = otherTrack
	if _, err := playback.Play(context.Background(), "guild-2", "q3"); err != nil {
		t.Fatalf("Play(guild-2) error = %v", err)
	}

	// End track 1 naturally so background auto-advance calls advance().
	blocking.finish()

	select {
	case <-blocking.closeEntered:
	case <-time.After(time.Second):
		t.Fatal("advance() did not call oldProvider.Close()")
	}

	// Old provider must be closed before conn.SetFrameProvider receives the new provider.
	conn1.mu.Lock()
	providersBeforeClose := len(conn1.providers)
	conn1.mu.Unlock()
	if providersBeforeClose != 1 {
		t.Fatalf("conn1 received %d providers before oldProvider.Close() returned, want 1", providersBeforeClose)
	}

	assertCrossGuildOpsUnblocked(t, playback, "guild-2", otherTrack)

	blocking.release()

	waitFor(t, func() bool {
		conn1.mu.Lock()
		defer conn1.mu.Unlock()
		return len(conn1.providers) == 2
	})

	current, err := playback.GetCurrentTrack(context.Background(), "guild-1")
	if err != nil || current != track2 {
		t.Fatalf("guild-1 current track = %v, err = %v; want %v", current, err, track2)
	}
}

func TestAdvanceClosesOldProviderWhenConnNil(t *testing.T) {
	queue := newMultiGuildQueue()
	track1 := &services.Track{ID: "track-1", Title: "Track 1", URL: "https://example.test/t1"}
	track2 := &services.Track{ID: "track-2", Title: "Track 2", URL: "https://example.test/t2"}

	oldProvider := newBlockingProvider()
	oldProvider.release()
	newProvider := newBlockingProvider()
	newProvider.release()

	providersByURL := map[string]ports.FrameProvider{
		track1.URL: oldProvider,
		track2.URL: newProvider,
	}
	streamer := &funcStreamer{
		stream: func(_ context.Context, url string) (ports.FrameProvider, error) {
			return providersByURL[url], nil
		},
	}

	var currentResolve *services.Track
	resolver := &funcResolver{resolve: func(context.Context, string) (*services.Track, error) {
		return currentResolve, nil
	}}

	playback := services.NewMusicPlaybackService(queue, resolver, streamer)
	t.Cleanup(func() {
		playback.Disconnect(context.Background(), "guild-1")
	})

	playback.SetVoiceConn("guild-1", &fakeConn{})
	currentResolve = track1
	if _, err := playback.Play(context.Background(), "guild-1", "q1"); err != nil {
		t.Fatalf("Play(track1) error = %v", err)
	}
	currentResolve = track2
	if _, err := playback.Play(context.Background(), "guild-1", "q2"); err != nil {
		t.Fatalf("Play(track2) error = %v", err)
	}

	// Simulate voice connection disappearing before auto-advance completes.
	playback.SetVoiceConn("guild-1", nil)
	oldProvider.finish()

	waitFor(t, func() bool {
		return oldProvider.closeCount.Load() >= 1 && newProvider.closeCount.Load() >= 1
	})
}

type funcResolver struct {
	resolve func(ctx context.Context, query string) (*services.Track, error)
}

func (r *funcResolver) Resolve(ctx context.Context, query string) (*services.Track, error) {
	return r.resolve(ctx, query)
}

func BenchmarkCrossGuildStatusDuringSlowSkipClose(b *testing.B) {
	const closeDelay = 100 * time.Millisecond

	queue := newMultiGuildQueue()
	track1 := &services.Track{ID: "track-1", Title: "Guild 1 Track", URL: "https://example.test/g1"}
	track2 := &services.Track{ID: "track-2", Title: "Guild 2 Track", URL: "https://example.test/g2"}

	var (
		mu       sync.Mutex
		nextSlow *blockingProvider
	)
	streamer := &funcStreamer{
		stream: func(_ context.Context, url string) (ports.FrameProvider, error) {
			if url == track1.URL {
				mu.Lock()
				p := nextSlow
				mu.Unlock()
				return p, nil
			}
			return newFakeProvider(), nil
		},
	}

	var resolveTrack *services.Track
	resolver := &funcResolver{resolve: func(context.Context, string) (*services.Track, error) {
		return resolveTrack, nil
	}}

	playback := services.NewMusicPlaybackService(queue, resolver, streamer)
	b.Cleanup(func() {
		playback.Disconnect(context.Background(), "guild-1")
		playback.Disconnect(context.Background(), "guild-2")
	})

	playback.SetVoiceConn("guild-1", &fakeConn{})
	playback.SetVoiceConn("guild-2", &fakeConn{})

	resolveTrack = track2
	if _, err := playback.Play(context.Background(), "guild-2", "q2"); err != nil {
		b.Fatalf("Play(guild-2) error = %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		slow := newDelayedCloseProvider(closeDelay)
		mu.Lock()
		nextSlow = slow
		mu.Unlock()
		resolveTrack = track1
		if _, err := playback.Play(context.Background(), "guild-1", "q1"); err != nil {
			b.Fatalf("Play(guild-1) error = %v", err)
		}

		skipDone := make(chan error, 1)
		go func() {
			skipDone <- playback.Skip(context.Background(), "guild-1")
		}()
		<-slow.closeEntered

		b.StartTimer()
		if _, err := playback.GetPlaybackStatus(context.Background(), "guild-2"); err != nil {
			b.Fatalf("GetPlaybackStatus(guild-2) error = %v", err)
		}
		b.StopTimer()

		if err := <-skipDone; err != nil {
			b.Fatalf("Skip(guild-1) error = %v", err)
		}
	}
}

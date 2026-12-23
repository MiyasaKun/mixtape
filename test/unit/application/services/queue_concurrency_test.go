package services_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	redisadapter "fiber_test/internal/adapters/outbound/redis"
	"fiber_test/internal/application/services"
)

// fakeRedisServer is a minimal in-process RESP2 server for unit testing
// QueueService concurrency, Redis round-trip counts, and multi-guild latency
// without requiring an external Redis process.
type fakeRedisServer struct {
	ln       net.Listener
	mu       sync.Mutex
	data     map[string][]byte
	hook     func(cmd, key string)
	getCount atomic.Int64
	setCount atomic.Int64
	delCount atomic.Int64
	closed   atomic.Bool
	wg       sync.WaitGroup
}

func startFakeRedis(tb testing.TB) *fakeRedisServer {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen fake redis: %v", err)
	}
	s := &fakeRedisServer{
		ln:   ln,
		data: make(map[string][]byte),
	}
	s.wg.Add(1)
	go s.serve()
	tb.Cleanup(func() { s.Close() })
	return s
}

func (s *fakeRedisServer) URL() string {
	return "redis://" + s.ln.Addr().String() + "/0?protocol=2"
}

func (s *fakeRedisServer) SetHook(fn func(cmd, key string)) {
	s.mu.Lock()
	s.hook = fn
	s.mu.Unlock()
}

func (s *fakeRedisServer) ResetCounts() {
	s.getCount.Store(0)
	s.setCount.Store(0)
	s.delCount.Store(0)
}

func (s *fakeRedisServer) TotalCommands() int64 {
	return s.getCount.Load() + s.setCount.Load() + s.delCount.Load()
}

func (s *fakeRedisServer) Close() {
	if s.closed.Swap(true) {
		return
	}
	_ = s.ln.Close()
	s.wg.Wait()
}

func (s *fakeRedisServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go s.handleConn(conn)
	}
}

func (s *fakeRedisServer) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer conn.Close()

	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)

	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "PING":
			_, _ = w.WriteString("+PONG\r\n")
		case "HELLO":
			_, _ = w.WriteString("-ERR unknown command 'HELLO'\r\n")
		case "CLIENT", "SELECT":
			_, _ = w.WriteString("+OK\r\n")
		case "GET":
			if len(args) < 2 {
				_, _ = w.WriteString("-ERR wrong number of arguments\r\n")
				break
			}
			key := args[1]
			s.runHook("GET", key)
			s.getCount.Add(1)
			s.mu.Lock()
			val, ok := s.data[key]
			s.mu.Unlock()
			if !ok {
				_, _ = w.WriteString("$-1\r\n")
			} else {
				_, _ = fmt.Fprintf(w, "$%d\r\n", len(val))
				_, _ = w.Write(val)
				_, _ = w.WriteString("\r\n")
			}
		case "SET":
			if len(args) < 3 {
				_, _ = w.WriteString("-ERR wrong number of arguments\r\n")
				break
			}
			key := args[1]
			val := []byte(args[2])
			s.runHook("SET", key)
			s.setCount.Add(1)
			s.mu.Lock()
			s.data[key] = val
			s.mu.Unlock()
			_, _ = w.WriteString("+OK\r\n")
		case "DEL":
			var deleted int
			for _, key := range args[1:] {
				s.runHook("DEL", key)
				s.delCount.Add(1)
				s.mu.Lock()
				if _, ok := s.data[key]; ok {
					delete(s.data, key)
					deleted++
				}
				s.mu.Unlock()
			}
			_, _ = fmt.Fprintf(w, ":%d\r\n", deleted)
		default:
			_, _ = fmt.Fprintf(w, "-ERR unknown command '%s'\r\n", cmd)
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

func (s *fakeRedisServer) runHook(cmd, key string) {
	s.mu.Lock()
	fn := s.hook
	s.mu.Unlock()
	if fn != nil {
		fn(cmd, key)
	}
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) == 0 {
		return nil, nil
	}
	if line[0] != '*' {
		return strings.Fields(line), nil
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for range count {
		lenLine, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		lenLine = strings.TrimRight(lenLine, "\r\n")
		if len(lenLine) == 0 || lenLine[0] != '$' {
			return nil, fmt.Errorf("expected bulk string length, got %q", lenLine)
		}
		n, err := strconv.Atoi(lenLine[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:n]))
	}
	return args, nil
}

func newTestQueueService(tb testing.TB) (*services.QueueService, *fakeRedisServer) {
	tb.Helper()
	srv := startFakeRedis(tb)
	cache, err := redisadapter.New(srv.URL())
	if err != nil {
		tb.Fatalf("redis.New(%s): %v", srv.URL(), err)
	}
	tb.Cleanup(func() { _ = cache.Close() })
	return services.NewQueueService(cache), srv
}

func TestQueueServiceDifferentGuildsDoNotBlockEachOther(t *testing.T) {
	qs, srv := newTestQueueService(t)

	guildABlocked := make(chan struct{})
	releaseGuildA := make(chan struct{})
	var blockOnce sync.Once

	srv.SetHook(func(cmd, key string) {
		if cmd == "GET" && key == "mixtape:queue:guild-a" {
			blockOnce.Do(func() {
				close(guildABlocked)
				<-releaseGuildA
			})
		}
	})

	guildADone := make(chan error, 1)
	go func() {
		_, err := qs.AddToQueue(context.Background(), "guild-a", &services.Track{ID: "a1", Title: "Track A"})
		guildADone <- err
	}()

	select {
	case <-guildABlocked:
	case <-time.After(2 * time.Second):
		t.Fatal("guild-a never reached Redis GET")
	}

	// While guild-a is blocked inside Redis I/O, guild-b's GetQueue and
	// AddToQueue must complete immediately without waiting on guild-a.
	guildBDone := make(chan error, 1)
	go func() {
		if _, err := qs.GetQueue(context.Background(), "guild-b"); err != nil {
			guildBDone <- err
			return
		}
		depth, err := qs.AddToQueue(context.Background(), "guild-b", &services.Track{ID: "b1", Title: "Track B"})
		if err == nil && depth != 1 {
			err = fmt.Errorf("guild-b AddToQueue depth = %d, want 1", depth)
		}
		guildBDone <- err
	}()

	select {
	case err := <-guildBDone:
		if err != nil {
			close(releaseGuildA)
			t.Fatalf("guild-b operations failed: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		close(releaseGuildA)
		t.Fatal("guild-b was blocked while guild-a waited on Redis")
	}

	close(releaseGuildA)
	if err := <-guildADone; err != nil {
		t.Fatalf("guild-a AddToQueue failed: %v", err)
	}
}

func TestQueueServiceSameGuildReadsRunConcurrently(t *testing.T) {
	qs, srv := newTestQueueService(t)
	if depth, err := qs.AddToQueue(context.Background(), "guild-1", &services.Track{ID: "t1", Title: "Track 1"}); err != nil || depth != 1 {
		t.Fatalf("seed AddToQueue = (%d, %v), want (1, nil)", depth, err)
	}

	var inFlight atomic.Int32
	bothEntered := make(chan struct{})
	var closeOnce sync.Once

	srv.SetHook(func(cmd, key string) {
		if cmd == "GET" && key == "mixtape:queue:guild-1" {
			if inFlight.Add(1) >= 2 {
				closeOnce.Do(func() { close(bothEntered) })
			}
			select {
			case <-bothEntered:
			case <-time.After(500 * time.Millisecond):
			}
		}
	})

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := qs.GetQueue(context.Background(), "guild-1")
			errs <- err
		}()
	}

	select {
	case <-bothEntered:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("concurrent GetQueue calls for the same guild serialized instead of sharing RLock")
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("GetQueue() error = %v", err)
		}
	}
}

func TestPlayRedisRoundTrips(t *testing.T) {
	qs, srv := newTestQueueService(t)
	provider := newFakeProvider()
	conn := &fakeConn{}
	track := &services.Track{ID: "t1", Title: "Song 1", URL: "https://example.test/1"}
	playback := services.NewMusicPlaybackService(
		qs,
		&fakeResolver{track: track},
		&fakeStreamer{provider: provider},
	)
	t.Cleanup(func() { playback.Disconnect(context.Background(), "guild-1") })
	playback.SetVoiceConn("guild-1", conn)

	srv.ResetCounts()
	res1, err := playback.Play(context.Background(), "guild-1", "query 1")
	if err != nil {
		t.Fatalf("idle Play() error = %v", err)
	}
	idleCmds := srv.TotalCommands()
	t.Logf("idle Play() Redis commands: total=%d (GET=%d, SET=%d, DEL=%d), position=%d",
		idleCmds, srv.getCount.Load(), srv.setCount.Load(), srv.delCount.Load(), res1.Position)
	if idleCmds != 4 {
		t.Errorf("idle Play() executed %d Redis commands, want 4", idleCmds)
	}

	srv.ResetCounts()
	res2, err := playback.Play(context.Background(), "guild-1", "query 2")
	if err != nil {
		t.Fatalf("busy Play() error = %v", err)
	}
	busyCmds := srv.TotalCommands()
	t.Logf("busy Play() Redis commands: total=%d (GET=%d, SET=%d, DEL=%d), position=%d",
		busyCmds, srv.getCount.Load(), srv.setCount.Load(), srv.delCount.Load(), res2.Position)
	if busyCmds != 2 {
		t.Errorf("busy Play() executed %d Redis commands, want 2", busyCmds)
	}
}

func TestQueueServiceSameGuildWritesSerializeAndClearSynchronizes(t *testing.T) {
	qs, _ := newTestQueueService(t)
	const workers = 16

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := qs.AddToQueue(context.Background(), "guild-sync", &services.Track{
				ID:    fmt.Sprintf("track-%d", id),
				Title: fmt.Sprintf("Track %d", id),
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("AddToQueue() error = %v", err)
		}
	}

	q, err := qs.GetQueue(context.Background(), "guild-sync")
	if err != nil {
		t.Fatalf("GetQueue() error = %v", err)
	}
	if q == nil || len(q.Tracks) != workers {
		t.Fatalf("len(Tracks) = %d, want %d", len(q.Tracks), workers)
	}

	if err := qs.ClearQueue(context.Background(), "guild-sync"); err != nil {
		t.Fatalf("ClearQueue() error = %v", err)
	}
	q, err = qs.GetQueue(context.Background(), "guild-sync")
	if err != nil {
		t.Fatalf("GetQueue() after ClearQueue error = %v", err)
	}
	if q != nil {
		t.Fatalf("GetQueue() after ClearQueue = %#v, want nil", q)
	}
}

func BenchmarkMultiGuildQueueConcurrency(b *testing.B) {
	qs, srv := newTestQueueService(b)
	const (
		numGuilds  = 8
		simulatedRTT = 2 * time.Millisecond
	)
	for i := range numGuilds {
		guildID := fmt.Sprintf("guild-%d", i)
		if _, err := qs.AddToQueue(context.Background(), guildID, &services.Track{ID: "seed", Title: "Seed"}); err != nil {
			b.Fatalf("seed AddToQueue(%s): %v", guildID, err)
		}
	}

	srv.SetHook(func(cmd, key string) {
		time.Sleep(simulatedRTT)
	})
	srv.ResetCounts()

	var (
		mu        sync.Mutex
		latencies = make([]time.Duration, 0, b.N)
		seq       atomic.Int64
	)

	b.ResetTimer()
	b.SetParallelism(numGuilds)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := seq.Add(1)
			guildID := fmt.Sprintf("guild-%d", n%numGuilds)
			start := time.Now()
			if n%2 == 0 {
				if _, err := qs.GetQueue(context.Background(), guildID); err != nil {
					b.Errorf("GetQueue(%s): %v", guildID, err)
				}
			} else {
				if _, err := qs.AddToQueue(context.Background(), guildID, &services.Track{ID: "t", Title: "Track"}); err != nil {
					b.Errorf("AddToQueue(%s): %v", guildID, err)
				}
			}
			d := time.Since(start)
			mu.Lock()
			latencies = append(latencies, d)
			mu.Unlock()
		}
	})
	b.StopTimer()

	slices.Sort(latencies)
	if len(latencies) > 0 {
		p95 := latencies[(len(latencies)*95)/100]
		b.ReportMetric(float64(p95.Microseconds())/1000.0, "p95-ms")
	}
	b.ReportMetric(float64(srv.TotalCommands())/float64(b.N), "redis-cmds/op")
}

func BenchmarkIdlePlayWithCover(b *testing.B) {
	qs, srv := newTestQueueService(b)
	const simulatedRTT = 1 * time.Millisecond
	srv.SetHook(func(cmd, key string) {
		time.Sleep(simulatedRTT)
	})
	srv.ResetCounts()

	track := &services.Track{ID: "t1", Title: "Song", URL: "https://example.test/song"}
	b.ResetTimer()
	for i := range b.N {
		guildID := fmt.Sprintf("idle-guild-%d", i)
		provider := newFakeProvider()
		playback := services.NewMusicPlaybackService(
			qs,
			&fakeResolver{track: track},
			&fakeStreamer{provider: provider},
		)
		playback.SetVoiceConn(guildID, &fakeConn{})
		if _, err := playback.PlayWithCover(context.Background(), guildID, "query", "https://example.test/cover.jpg"); err != nil {
			b.Fatalf("PlayWithCover(): %v", err)
		}
		playback.Disconnect(context.Background(), guildID)
	}
	b.StopTimer()

	b.ReportMetric(float64(srv.TotalCommands())/float64(b.N), "redis-cmds/op")
}

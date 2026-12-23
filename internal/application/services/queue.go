package services

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"sync"

	"fiber_test/internal/adapters/outbound/redis"
	"fiber_test/internal/application/ports"
	"fiber_test/internal/infrastructure/logging"

	redispkg "github.com/redis/go-redis/v9"
)

// queueKeyPrefix is the Redis key namespace for guild queues.
const queueKeyPrefix = "mixtape:queue:"

// QueueService manages per-guild play queues, persisted as JSON blobs in
// Redis. Each guild's queue is keyed by mixtape:queue:{guildID}. Per-guild
// read-write locks serialize read-modify-write operations within a guild
// without blocking unrelated guilds or serializing concurrent reads.
type QueueService struct {
	cache   *redis.Redis
	logger  *logging.Logger
	metrics ports.Metrics

	mu    sync.Mutex
	locks map[string]*guildLock
}

// guildLock pairs a per-guild read-write mutex with an active reference count
// guarded by QueueService.mu so unused entries are cleaned up safely.
type guildLock struct {
	mu   sync.RWMutex
	refs int
}

// NewQueueService builds a queue service backed by the given Redis cache.
// Telemetry is an optional trailing option; without it the service logs to a
// discard sink and emits no metrics.
func NewQueueService(cache *redis.Redis, telem ...Telemetry) *QueueService {
	deps := resolveTelemetry(telem)
	return &QueueService{
		cache:   cache,
		logger:  deps.logger,
		metrics: deps.metrics,
		locks:   make(map[string]*guildLock),
	}
}

// acquireGuildLock returns the per-guild lock entry and increments its
// reference count under s.mu. Callers must pair this with releaseGuildLock.
func (s *QueueService) acquireGuildLock(guildID string) *guildLock {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.locks == nil {
		s.locks = make(map[string]*guildLock)
	}
	lock, ok := s.locks[guildID]
	if !ok {
		lock = &guildLock{}
		s.locks[guildID] = lock
	}
	lock.refs++
	return lock
}

// releaseGuildLock decrements the reference count for a guild lock and removes
// it from the map when no goroutines hold or await it.
func (s *QueueService) releaseGuildLock(guildID string, lock *guildLock) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lock.refs--
	if lock.refs == 0 && s.locks[guildID] == lock {
		delete(s.locks, guildID)
	}
}

// rlockGuild acquires a shared read lock for the given guild and returns an
// unlock function that releases the lock and its map reference.
func (s *QueueService) rlockGuild(guildID string) func() {
	lock := s.acquireGuildLock(guildID)
	lock.mu.RLock()
	return func() {
		lock.mu.RUnlock()
		s.releaseGuildLock(guildID, lock)
	}
}

// lockGuild acquires an exclusive write lock for the given guild and returns
// an unlock function that releases the lock and its map reference.
func (s *QueueService) lockGuild(guildID string) func() {
	lock := s.acquireGuildLock(guildID)
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		s.releaseGuildLock(guildID, lock)
	}
}

// Queue is the play queue of a single guild. It only contains tracks that
// have not been played yet: the playback service pops the front track when it
// starts playing, so already-played tracks are removed from the queue.
type Queue struct {
	GuildID  string
	Tracks   []*Track
	LoopMode string
}

// GetQueue returns the queue for a guild, or nil if none exists yet.
func (s *QueueService) GetQueue(ctx context.Context, guildID string) (*Queue, error) {
	unlock := s.rlockGuild(guildID)
	defer unlock()

	return s.getQueue(ctx, guildID)
}

// AddToQueue appends a track to the guild's queue, creating the queue if it
// does not exist yet, and returns the updated queue length.
func (s *QueueService) AddToQueue(ctx context.Context, guildID string, track *Track) (int, error) {
	log := s.logger.With("guild_id", guildID)

	unlock := s.lockGuild(guildID)
	defer unlock()

	queue, err := s.getQueue(ctx, guildID)
	if err != nil {
		log.Error("failed to read queue before adding track", "error", err)
		return 0, err
	}
	if queue == nil {
		queue = &Queue{GuildID: guildID}
	}
	queue.Tracks = append(queue.Tracks, track)

	if err := s.saveQueue(ctx, queue); err != nil {
		log.Error("failed to persist queue after adding track", "track", track.Title, "error", err)
		return 0, err
	}

	depth := len(queue.Tracks)
	s.metrics.QueueDepth(guildID, depth)
	log.Debug("track added to queue", "track", track.Title, "depth", depth)
	return depth, nil
}

// SaveQueue persists a queue for the playback service after it advances to a
// new track. Callers that modify a queue should prefer the higher-level queue
// methods when possible.
func (s *QueueService) SaveQueue(ctx context.Context, queue *Queue) error {
	unlock := s.lockGuild(queue.GuildID)
	defer unlock()

	return s.saveQueue(ctx, queue)
}

// RemoveFromQueue removes the track at the given index.
func (s *QueueService) RemoveFromQueue(ctx context.Context, guildID string, index int) error {
	unlock := s.lockGuild(guildID)
	defer unlock()

	queue, err := s.getQueue(ctx, guildID)
	if err != nil {
		return err
	}
	if queue == nil || index < 0 || index >= len(queue.Tracks) {
		return errors.New("invalid queue index")
	}

	queue.Tracks = append(queue.Tracks[:index], queue.Tracks[index+1:]...)

	return s.saveQueue(ctx, queue)
}

// ClearQueue removes the entire queue for a guild.
func (s *QueueService) ClearQueue(ctx context.Context, guildID string) error {
	unlock := s.lockGuild(guildID)
	defer unlock()

	if err := s.cache.Client().Del(ctx, queueKey(guildID)).Err(); err != nil {
		s.logger.With("guild_id", guildID).Error("failed to clear queue", "error", err)
		return err
	}
	s.metrics.QueueDepth(guildID, 0)
	s.logger.With("guild_id", guildID).Info("queue cleared")
	return nil
}

// ShuffleQueue randomly reorders the tracks in a guild's queue.
func (s *QueueService) ShuffleQueue(ctx context.Context, guildID string) error {
	unlock := s.lockGuild(guildID)
	defer unlock()

	queue, err := s.getQueue(ctx, guildID)
	if err != nil {
		return err
	}
	if queue == nil {
		return nil
	}

	rand.Shuffle(len(queue.Tracks), func(i, j int) {
		queue.Tracks[i], queue.Tracks[j] = queue.Tracks[j], queue.Tracks[i]
	})

	return s.saveQueue(ctx, queue)
}

// SetLoopMode persists the loop mode ("all", "one", or "") for a guild.
// Playback itself does not honor the mode yet.
func (s *QueueService) SetLoopMode(ctx context.Context, guildID string, mode string) error {
	unlock := s.lockGuild(guildID)
	defer unlock()

	queue, err := s.getQueue(ctx, guildID)
	if err != nil {
		return err
	}
	if queue == nil {
		queue = &Queue{GuildID: guildID}
	}
	queue.LoopMode = mode

	return s.saveQueue(ctx, queue)
}

// getQueue reads and decodes the queue for a guild. Callers must hold the
// guild's read or write lock.
func (s *QueueService) getQueue(ctx context.Context, guildID string) (*Queue, error) {
	raw, err := s.cache.Client().Get(ctx, queueKey(guildID)).Bytes()
	if err != nil {
		if errors.Is(err, redispkg.Nil) {
			return nil, nil
		}
		return nil, err
	}

	var queue Queue
	if err := json.Unmarshal(raw, &queue); err != nil {
		return nil, err
	}
	return &queue, nil
}

// saveQueue encodes and stores the queue. Callers must hold the guild's write
// lock.
func (s *QueueService) saveQueue(ctx context.Context, queue *Queue) error {
	raw, err := json.Marshal(queue)
	if err != nil {
		return err
	}
	return s.cache.Client().Set(ctx, queueKey(queue.GuildID), raw, 0).Err()
}

func queueKey(guildID string) string {
	return queueKeyPrefix + guildID
}

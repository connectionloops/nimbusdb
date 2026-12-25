// Package db answers NimbusDb requests that arrive over NATS.
package db

import (
	"NimbusDb/cache"
	"NimbusDb/configurations"
	"NimbusDb/metrics"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog/log"
)

// ShardOwnersQueueGroup is the queue group of the shard subscriptions.
// When several processes serve the same shard, NATS gives each request to one of them.
const ShardOwnersQueueGroup = "shard-owners"

// Store is the object storage a Server needs. *blob.Client implements it.
// Errors are told apart with errors.Is and the typed errors of package blob.
// Implementations must stop work and return when ctx is done.
type Store interface {
	// Read returns the content of an object, or blob.ErrTooLarge without downloading
	// the object when it has more than maxSize bytes.
	Read(ctx context.Context, bucketName, fileName string, maxSize int64) ([]byte, error)
	// Write creates or replaces an object.
	Write(ctx context.Context, bucketName, fileName string, data []byte) error
	// WriteIfAbsent creates an object, or returns blob.ErrAlreadyExists when it exists.
	WriteIfAbsent(ctx context.Context, bucketName, fileName string, data []byte) error

	// Create is WriteIfAbsent that also stores an attempt id with the object. It must
	// send the request once and never again on its own.
	Create(ctx context.Context, bucketName, fileName string, data []byte, attempt string) error
	// Head returns the attempt id an object was created with, empty if it has none,
	// or blob.ErrNotFound when the object does not exist. It downloads nothing.
	Head(ctx context.Context, bucketName, fileName string) (attempt string, err error)
	// ReadWithETag is Read that also returns the etag of the object, which changes
	// whenever the object is written.
	ReadWithETag(ctx context.Context, bucketName, fileName string, maxSize int64) (data []byte, etag string, err error)
	// Replace writes an object only if it still has the given etag, or, with an empty
	// etag, only if it does not exist. It returns the new etag. Every other state of
	// the object is an error.
	Replace(ctx context.Context, bucketName, fileName string, data []byte, etag string) (newETag string, err error)
}

// request is one shard operation on its way from the NATS callback to a worker.
type request struct {
	// msg is the NATS message, needed for the write data and for the reply.
	msg *nats.Msg
	// headers are the validated headers of the message.
	headers ShardOperationHeaders
	// operation is the metrics label of the request, one of the metrics.Operation constants.
	operation string
	// received is when the callback got the message. The deadline counts from here,
	// so time spent waiting in a queue is part of the request timeout.
	received time.Time
}

// Server owns the NATS subscriptions of NimbusDb and the workers that carry out requests.
//
// It guarantees that two requests for the same key never overlap on their worker and run in
// the order they arrived on their shard subject, that a request it cannot take is refused
// with 503 instead of waiting without limit, and that every request it has received gets
// exactly one final answer. At most workerCount + lineReaders * maxConcurrentReads storage
// operations run at the same time. Ordering across several processes is not guaranteed.
//
// Create it with NewServer, call Start once and Shutdown once.
type Server struct {
	// cfg is the application configuration.
	cfg *configurations.Config
	// nc is the NATS connection for subscriptions and replies. The Server does not close it.
	nc *nats.Conn
	// store is the object storage.
	store Store
	// metrics records what the Server does.
	metrics *metrics.Metrics
	// state tells which shards this node serves.
	state *configurations.State
	// shardCount is the number of shards, the divisor of ShardOf.
	shardCount uint64
	// now returns the current time. Tests replace it to let a request expire without waiting.
	now func() time.Time
	// fillPointsFrom is the time from which point reads may fill the point cache. It is
	// set by Start and only read afterwards.
	fillPointsFrom time.Time
	// writeRetryPause is the longest pause between two tries of a point write.
	// It is a field so that tests do not have to wait.
	writeRetryPause time.Duration

	// points caches point objects, see point.go.
	points *cache.Cache[[]byte]
	// uncacheable holds the keys whose point object must not be cached any more.
	uncacheable *uncacheableKeys
	// lines caches what is known about the ends of lines, see line.go.
	lines *cache.Cache[lineState]

	// queues has one queue per worker. Only NATS callbacks send to them, and they are
	// closed only after every subscription has finished its last callback.
	queues []chan request
	// workers counts the running worker goroutines.
	workers sync.WaitGroup
	// lineReads is the queue of the line readers. Only workers send to it, and it is
	// closed only after the last worker has ended.
	lineReads chan lineReadJob
	// lineReaders counts the running line reader goroutines.
	lineReaders sync.WaitGroup
	// stopping is closed when Shutdown begins. It tells line readers to end their page.
	stopping chan struct{}
	// subs are all subscriptions of the Server.
	subs []*nats.Subscription
	// openSubs counts the subscriptions whose callbacks may still run.
	openSubs sync.WaitGroup

	// okBody is the reply body of a successful write.
	okBody []byte
	// shardCountBody is the reply body of getShardCount.
	shardCountBody []byte
	// statusHeaders holds the reply headers for every status code.
	statusHeaders map[int]nats.Header
}

// NewServer creates a Server. Nothing runs until Start is called.
//
// params:
//   - cfg: The application configuration (shard count, subject prefix, worker settings)
//   - nc: A connected NATS connection. It stays owned by the caller.
//   - store: The object storage
//   - m: The metrics to update
//   - state: The shards this node serves
//
// return:
//   - *Server: The server
//   - error: An error if a dependency is missing
func NewServer(cfg *configurations.Config, nc *nats.Conn, store Store, m *metrics.Metrics, state *configurations.State) (*Server, error) {
	if cfg == nil || nc == nil || store == nil || m == nil || state == nil {
		return nil, errors.New("db server needs a configuration, a NATS connection, a store, metrics and a state")
	}
	// The shard of a request is a remainder of a division by the shard count
	if cfg.ShardCount < 1 {
		return nil, errors.New("db server needs a shard count of at least 1")
	}

	queues := make([]chan request, cfg.Db.WorkerCount)
	for i := range queues {
		queues[i] = make(chan request, cfg.Db.WorkerQueueSize)
	}
	s := &Server{
		cfg:             cfg,
		nc:              nc,
		store:           store,
		metrics:         m,
		state:           state,
		shardCount:      uint64(cfg.ShardCount),
		now:             time.Now,
		writeRetryPause: defaultWriteRetryPause,
		points:          cache.New(mebibytes(cfg.Db.PointCacheMb), func(object []byte) int { return len(object) }),
		uncacheable:     newUncacheableKeys(),
		lines:           cache.New(mebibytes(cfg.Db.ManifestCacheMb), sizeOfLineState),
		queues:          queues,
		lineReads:       make(chan lineReadJob, cfg.Db.LineReaders),
		stopping:        make(chan struct{}),
		okBody:          jsonBody(StatusResponse{Status: SuccessCode}),
		shardCountBody:  jsonBody(ShardsResponse{ShardCount: cfg.ShardCount}),
		statusHeaders:   newStatusHeaders(),
	}
	// The count of dropped messages lives in the subscriptions, so the metrics read it from here.
	m.SetDroppedSource(s.Dropped)
	m.SetCacheSource(metrics.CachePoint, func() metrics.CacheStats { return cacheStats(s.points.Stats()) })
	m.SetCacheSource(metrics.CacheManifest, func() metrics.CacheStats { return cacheStats(s.lines.Stats()) })
	return s, nil
}

// cacheStats picks the numbers of a cache that the metrics show.
func cacheStats(stats cache.Stats) metrics.CacheStats {
	return metrics.CacheStats{Hits: stats.Hits, Misses: stats.Misses, Evictions: stats.Evictions, Bytes: stats.Bytes}
}

// mebibytes converts a size in MiB from the configuration to bytes.
func mebibytes(size int) int64 {
	return int64(size) << 20
}

// Start starts the workers and the line readers and subscribes to the getShardCount subject and to the
// operation subject of every shard in the state.
// It returns only after the NATS server has seen all subscriptions, so that a
// subscription the server denies fails the start instead of leaving a shard silently unserved.
// When Start fails it has already stopped everything it started.
//
// return:
//   - error: An error if a subscription could not be made or was denied
func (s *Server) Start() error {
	s.fillPointsFrom = s.now().Add(s.cfg.Db.PointCacheDelay)
	for _, queue := range s.queues {
		s.workers.Add(1)
		go s.runWorker(queue)
	}

	for range s.cfg.Db.LineReaders {
		s.lineReaders.Add(1)
		go s.runLineReader()
	}

	err := s.subscribeAll()
	if err != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
		defer cancel()
		err = errors.Join(err, s.Shutdown(stopCtx))
	}
	return err
}

// subscribeAll makes all subscriptions and checks that the NATS server accepted them.
func (s *Server) subscribeAll() error {
	prefix := s.cfg.NATS.SubjectPrefix

	// Subscribe to shard count requests with the queue group as specified in API docs
	err := s.subscribe(prefix+".config.getShardCount", configurations.SystemHandlersQueueGroup, s.getShardCount)

	// Subscribe to each shard operation subject
	shardIDs := s.state.GetShardIDs()
	for i := 0; i < len(shardIDs) && err == nil; i++ {
		subject := fmt.Sprintf("%s.shards.%d.op", prefix, shardIDs[i])
		shardID := uint64(shardIDs[i])
		err = s.subscribe(subject, ShardOwnersQueueGroup, func(msg *nats.Msg) { s.handleShardOperation(shardID, msg) })
	}
	if err != nil {
		return err
	}

	// The NATS server reports a refused subscription asynchronously. Its answer to the
	// flush comes after the answers to all subscriptions, so after the flush the
	// last error of the connection tells whether one of them was refused.
	if err = s.nc.Flush(); err == nil {
		err = subscriptionRefusal(s.nc.LastError())
	}
	if err != nil {
		return fmt.Errorf("NATS server did not accept the subscriptions: %w", err)
	}
	log.Info().Int("subscriptions", len(s.subs)).Str("subjectPrefix", prefix).Msg("Subscribed to NATS subjects")
	return nil
}

// subscriptionRefusal tells whether the last error of the NATS connection means that
// the NATS server refused a subscription. The last error can also be older than the
// subscriptions and unrelated to them: with several NATS URLs it may come from a
// server that refused the credentials before another one accepted them.
//
// params:
//   - lastError: The last error of the NATS connection, may be nil.
//
// return:
//   - error: lastError if the NATS server refused a subscription, nil otherwise.
func subscriptionRefusal(lastError error) error {
	if errors.Is(lastError, nats.ErrPermissionViolation) || errors.Is(lastError, nats.ErrMaxSubscriptionsExceeded) {
		return lastError
	}
	return nil
}

// subscribe makes one queue subscription and tracks it for Shutdown.
func (s *Server) subscribe(subject, queueGroup string, handler nats.MsgHandler) error {
	sub, err := s.nc.QueueSubscribe(subject, queueGroup, handler)
	if err != nil {
		return fmt.Errorf("failed to subscribe to %s: %w", subject, err)
	}
	// nats.go calls the closed handler after the last callback of the subscription
	// has returned, whatever the reason for closing was.
	s.openSubs.Add(1)
	sub.SetClosedHandler(func(string) { s.openSubs.Done() })
	s.subs = append(s.subs, sub)
	return nil
}

// Shutdown stops the Server without losing requests it has already received: every
// request delivered by NATS is answered before Shutdown returns nil.
// The order matters. First the subscriptions are drained, which stops new messages and
// lets the callbacks finish (during a NATS outage they are closed without draining).
// Only then are the worker queues closed, because a callback that sends to a closed
// queue would panic. Then the workers finish what is queued, and after them the line
// readers, which end the page they are sending as soon as Shutdown has begun.
// The NATS connection is left open so the caller can flush the last replies.
//
// params:
//   - ctx: Limits the wait. Storage calls end with the request timeout, so a
//     limit above the request timeout is normally not reached.
//
// return:
//   - error: An error if ctx ended first. Requests may then be unanswered.
func (s *Server) Shutdown(ctx context.Context) error {
	// Draining asks the NATS server to stop sending and then delivers what is pending.
	// Without a connection there is nobody to ask: nats.go would wait ten seconds for
	// an answer, and replies could not be sent anyway. Then the subscriptions are just closed.
	close(s.stopping)
	connected := s.nc.IsConnected()
	for _, sub := range s.subs {
		stop := sub.Unsubscribe
		if connected {
			stop = sub.Drain
		}
		// This only fails when the subscription or the connection is already closed.
		// Then no new messages arrive either and the closed handler still runs.
		if err := stop(); err != nil {
			log.Debug().Err(err).Str("subject", sub.Subject).Msg("Subscription was already closed")
		}
	}
	if !waitFor(ctx, &s.openSubs) {
		return fmt.Errorf("shutdown limit reached while subscriptions were still delivering messages, %d requests left in queues", s.queued())
	}

	for _, queue := range s.queues {
		close(queue)
	}
	if !waitFor(ctx, &s.workers) {
		return fmt.Errorf("shutdown limit reached while workers were still busy, %d requests left in queues", s.queued())
	}

	// No worker is left that could hand over another line read
	close(s.lineReads)
	if !waitFor(ctx, &s.lineReaders) {
		return fmt.Errorf("shutdown limit reached while line reads were still being served, %d left in the queue", len(s.lineReads))
	}
	return nil
}

// isStopping reports whether Shutdown has begun.
func (s *Server) isStopping() bool {
	select {
	case <-s.stopping:
		return true
	default:
		return false
	}
}

// queued returns the number of requests waiting in worker queues.
func (s *Server) queued() int {
	total := 0
	for _, queue := range s.queues {
		total += len(queue)
	}
	return total
}

// waitFor waits for a WaitGroup, but not longer than ctx allows.
//
// return:
//   - bool: True if the WaitGroup finished, false if ctx ended first
func waitFor(ctx context.Context, group *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() {
		group.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// Dropped returns how many messages nats.go has dropped because a subscription of this
// Server had too many messages pending. Such requests get no reply at all.
//
// return:
//   - int: The number of dropped messages since Start
func (s *Server) Dropped() int {
	total := 0
	for _, sub := range s.subs {
		// Dropped fails for a closed subscription, which then counts as zero.
		if dropped, err := sub.Dropped(); err == nil {
			total += dropped
		}
	}
	return total
}

// runWorker carries out the requests of one queue, one at a time, until the queue is closed.
func (s *Server) runWorker(queue <-chan request) {
	defer s.workers.Done()
	for req := range queue {
		s.metrics.Queued.Dec()
		s.metrics.InFlight.Inc()
		s.serve(req)
		s.metrics.InFlight.Dec()
	}
}

// serve is what a worker does with one request: carry it out, answer it, and then
// whatever is left to do for it that the client does not have to wait for.
func (s *Server) serve(req request) {
	resp := s.process(req)
	if !resp.handedOver {
		s.reply(req, resp)
	}
	// The client has its answer. Now there is time for the hint of the next cold start.
	if resp.position > 0 && resp.position%manifestInterval == 0 {
		s.saveManifest(req, resp.position)
	}
}

// process carries out one request within its deadline and returns the response.
// A request whose deadline has already passed is refused without touching storage:
// the client has given up, and a late write could overwrite newer data.
// A panic is turned into a 500 response so that one bad request does not take the
// worker, and with it a share of all objects, out of service.
func (s *Server) process(req request) (resp response) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Interface("panic", recovered).Bytes("stack", debug.Stack()).
				Str("subject", req.msg.Subject).Msg("Recovered from panic while handling a request")
			resp = failure(ErrorCodeInternalServerError, "internal error")
		}
	}()

	deadline := req.received.Add(s.cfg.Db.RequestTimeout)
	if !s.now().Before(deadline) {
		return failure(ErrorCodeUnavailable, "request waited too long and was not processed, retry later")
	}
	if req.headers.OperationType == PointRead {
		if resp, cached := s.cachedPoint(req); cached {
			return resp
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	return s.handle(ctx, req)
}

// reply sends the response to the requester and records the request in the metrics.
// Every request ends here, exactly once.
func (s *Server) reply(req request, resp response) {
	// A message without a reply subject was published, not requested: nobody is listening.
	if req.msg.Reply != "" {
		out := nats.Msg{Subject: req.msg.Reply, Header: s.statusHeaders[resp.status], Data: resp.body}
		if err := s.nc.PublishMsg(&out); err != nil {
			log.Error().Err(err).Str("subject", req.msg.Subject).Int("status", resp.status).
				Msg("Failed to send NATS response")
		}
	}
	s.metrics.ObserveRequest(req.operation, resp.status, s.now().Sub(req.received))
}

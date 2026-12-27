package db

import (
	"NimbusDb/blob"
	"NimbusDb/metrics"
	"context"
	"errors"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog/log"
)

// A line read returns the objects of a line in order, a page at a time. The client
// names the position to start from and gets one message per object, each with its
// position in a header, and then exactly one final message without that header. The
// final message says where the next page starts and whether the line ended there, or
// why the page stopped early. So a client reads until the first message without a
// position, and it can always go on from "next".
//
// A page costs many requests to the object store, far too many for the worker of
// the key, which would keep all other keys of that worker waiting. The worker only
// looks up where the line ends, which keeps the read in order with the writes of the
// key, and then hands the request to one of a few line readers.

const (
	// PositionHeader is the reply header of a line read that carries the position of
	// the object in the message. The final message of a page does not have it.
	PositionHeader = "nimbusPosition"

	// DefaultLineReadLimit is the number of objects in a page when the request names
	// none, and the most a request may ask for.
	DefaultLineReadLimit = 1000

	// maxPageBytes ends a page once its objects add up to this size, so that a page
	// of large objects does not take arbitrarily long or flood a slow client.
	maxPageBytes = 8 << 20

	// pageTimeShare is the part of the request timeout after which a page starts no
	// further requests to the object store: one half. The rest is for the requests
	// that are under way and for the final message to reach the client in time.
	pageTimeShare = 2
)

// errFetchPanic stands in for the result of a fetch that panicked.
var errFetchPanic = errors.New("panic while fetching a line object")

// lineReadJob is a line read on its way from the worker of its key to a line reader.
type lineReadJob struct {
	// req is the request.
	req request
	// last is the end of the line as the worker knew it when it handled the request.
	// Every object up to there must exist; behind it there may be more.
	last int64
}

// lineRead is the part of a line read that the worker of the key does: it finds out
// where the line ends and passes the request on. The reply then comes from the line
// reader, unless the request fails right here.
//
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request
//
// return:
//   - response: A failure, or the note that a line reader will answer
func (s *Server) lineRead(ctx context.Context, req request) response {
	// The objects go to the reply subject. Without one there is nobody to read for.
	if req.msg.Reply == "" {
		return failure(ErrorCodeBadRequest, "a line read needs a reply subject")
	}
	state, err := s.lineEnd(ctx, req.headers.PartitionKey)
	if err != nil {
		return s.lineFailure(req, err, "Failed to find the end of the line")
	}
	// Like the queue of a worker, the queue of the readers never blocks the sender
	select {
	case s.lineReads <- lineReadJob{req: req, last: state.last}:
		return response{handedOver: true}
	default:
		return failure(ErrorCodeUnavailable, "server is busy with line reads, retry later")
	}
}

// runLineReader serves line reads, one page at a time, until the queue is closed.
func (s *Server) runLineReader() {
	defer s.lineReaders.Done()
	for job := range s.lineReads {
		s.metrics.InFlight.Inc()
		s.reply(job.req, s.readPage(job))
		s.metrics.LineReadPages.Inc()
		s.metrics.InFlight.Dec()
	}
}

// page is the progress of one page of a line read.
type page struct {
	// req is the request.
	req request
	// next is the first position that has not been sent.
	next int64
	// sent is the number of objects sent, bytes their total size.
	sent  int
	bytes int64
	// end is true once the object store has said that there is no object at next.
	end bool
	// header is the header of the object messages. It is reused for every object of
	// the page; only the position in it changes.
	header nats.Header
}

// fetched is the result of getting one line object from the object store.
type fetched struct {
	data []byte
	err  error
}

// readPage sends the objects of one page and returns the final message of the page.
// Whatever happens, there is a final message: after a failure it carries the status
// and the reason, and a panic is turned into a failure here like in a worker.
//
// params:
//   - job: The line read
//
// return:
//   - response: The final message
func (s *Server) readPage(job lineReadJob) (resp response) {
	p := &page{
		req:    job.req,
		next:   job.req.headers.From,
		header: nats.Header{StatusHeader: []string{strconv.Itoa(SuccessCode)}, PositionHeader: []string{""}},
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Interface("panic", recovered).Bytes("stack", debug.Stack()).
				Str("subject", job.req.msg.Subject).Msg("Recovered from panic while reading a line")
			resp = p.failed(ErrorCodeInternalServerError, "internal error")
		}
	}()

	deadline := job.req.received.Add(s.cfg.Db.RequestTimeout)
	if !s.now().Before(deadline) {
		return failure(ErrorCodeUnavailable, "request waited too long and was not processed, retry later")
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	last, behindTheEnd, err := s.startOfPage(ctx, job)
	switch {
	case err != nil:
		return s.lineFailure(job.req, err, "Failed to find the end of the line")
	case behindTheEnd && last == 0:
		return noLine()
	case behindTheEnd:
		p.next, p.end = last+1, true
		return p.done()
	}
	return s.sendObjects(ctx, p, last, job.req.received.Add(s.cfg.Db.RequestTimeout/pageTimeShare))
}

// startOfPage decides whether the page starts inside the line.
// Normally it does: the worker knows the end, and the page starts at or before the
// first position behind it. A request for a position further out is either behind the
// end, or the line has grown without this server noticing, through another writer or
// a write whose answer was lost. Only looking tells which, so the end is searched
// then. The result is not remembered: that is for the worker of the key alone.
//
// The search only asks whether files exist, and not every object store tells a missing
// bucket from a missing file there. Here its result goes to the client without anything
// being read, so the first missing file is read as well: that answer is never ambiguous.
//
// return:
//   - last: The end of the line as far as it is known now
//   - behindTheEnd: True if the page would start more than one position behind the end
//   - err: A typed error of package blob
func (s *Server) startOfPage(ctx context.Context, job lineReadJob) (last int64, behindTheEnd bool, err error) {
	from := job.req.headers.From
	if from <= job.last+1 {
		return job.last, false, nil
	}
	key := job.req.headers.PartitionKey
	last, err = s.searchEnd(ctx, key, job.last)
	if err != nil || from <= last+1 {
		return last, false, err
	}
	missing := s.fetchObject(ctx, key, last+1, s.maxLineObjectSize())
	switch {
	case missing.err == nil, errors.Is(missing.err, blob.ErrNotFound), errors.Is(missing.err, blob.ErrTooLarge):
		return last, true, nil
	default:
		return last, false, missing.err
	}
}

// sendObjects gets the objects of a page from the object store and sends them in order.
//
// Up to the known end of the line several objects are fetched at the same time,
// because they are known to exist. Behind it the page goes on one object at a time
// until the object store has none: that is how objects are found that this server
// does not know of, and where the line really ends.
//
// The page ends at the limit of the request, at maxPageBytes, at the end of the line,
// when the time for the page is used up, and when the server shuts down. In the last
// two cases it still makes one round first, so that a page has an object if there is one.
//
// params:
//   - ctx: Carries the deadline of the request
//   - p: The page; next is the position to start from
//   - last: The known end of the line
//   - stopAt: When to start no further round
//
// return:
//   - response: The final message
func (s *Server) sendObjects(ctx context.Context, p *page, last int64, stopAt time.Time) response {
	key := p.req.headers.PartitionKey
	maxSize := s.maxLineObjectSize()
	round := make([]fetched, s.cfg.Db.MaxConcurrentReads)

	for {
		count := int64(1)
		if p.next <= last {
			count = min(int64(len(round)), last-p.next+1, int64(p.req.headers.Limit-p.sent))
		}
		s.fetchObjects(ctx, key, p.next, maxSize, round[:count])

		for _, object := range round[:count] {
			switch {
			case errors.Is(object.err, blob.ErrNotFound) && p.next > last:
				// The end of the line. With nothing before it, there is no line at all.
				if p.next == 1 {
					return noLine()
				}
				p.end = true
				return p.done()
			case errors.Is(object.err, blob.ErrNotFound):
				log.Error().Str("partitionKey", key).Int64("position", p.next).Int64("last", last).
					Msg("A line is damaged: an object before its end does not exist")
				return p.failed(ErrorCodeInternalServerError, "the line is damaged: an object before its end does not exist")
			case object.err != nil:
				_, status, description := classifyStorageError(object.err)
				logStorageFailure(p.req, status, object.err, "Failed to read an object of a line")
				return p.failed(status, description)
			}
			if err := s.sendObject(p, object.data); err != nil {
				log.Error().Err(err).Str("subject", p.req.msg.Subject).Msg("Failed to send an object of a line")
				return p.failed(ErrorCodeInternalServerError, "an object of the line could not be sent")
			}
			if p.sent == p.req.headers.Limit || p.bytes >= maxPageBytes {
				return p.done()
			}
		}

		if s.isStopping() || !s.now().Before(stopAt) {
			return p.done()
		}
	}
}

// fetchObjects gets consecutive objects of a line from the object store, all at the
// same time, and waits for all of them.
//
// params:
//   - ctx: Carries the deadline of the request
//   - key: The normalised partition key
//   - first: The position of the first object
//   - maxSize: The largest object that fits into a reply
//   - into: Receives the results; its length is the number of objects to get
func (s *Server) fetchObjects(ctx context.Context, key string, first, maxSize int64, into []fetched) {
	if len(into) == 1 {
		into[0] = s.fetchObject(ctx, key, first, maxSize)
		return
	}
	var all sync.WaitGroup
	for i := range into {
		all.Go(func() { into[i] = s.fetchObject(ctx, key, first+int64(i), maxSize) })
	}
	all.Wait()
}

// fetchObject gets one object of a line. It runs on a goroutine of its own, where
// nobody else would catch a panic, so it turns a panic into an error itself.
func (s *Server) fetchObject(ctx context.Context, key string, position, maxSize int64) (result fetched) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Interface("panic", recovered).Bytes("stack", debug.Stack()).
				Str("partitionKey", key).Int64("position", position).
				Msg("Recovered from panic while fetching a line object")
			result = fetched{err: errFetchPanic}
		}
	}()
	started := s.now()
	data, err := s.store.Read(ctx, lineObject(key, position), maxSize)
	s.observeStorage(metrics.StorageRead, started, err)
	return fetched{data: data, err: err}
}

// sendObject sends the object at the next position of the page to the client.
// The bytes go to NATS as the store returned them, without a copy.
func (s *Server) sendObject(p *page, data []byte) error {
	p.header[PositionHeader][0] = strconv.FormatInt(p.next, 10)
	out := nats.Msg{Subject: p.req.msg.Reply, Header: p.header, Data: data}
	if err := s.nc.PublishMsg(&out); err != nil {
		return err
	}
	p.next++
	p.sent++
	p.bytes += int64(len(data))
	s.metrics.ObservePayload(metrics.OperationLineRead, len(data))
	s.metrics.LineReadObjects.Inc()
	return nil
}

// done builds the final message of a page that ended without a failure.
func (p *page) done() response {
	return response{status: SuccessCode, body: jsonBody(LineReadResponse{Status: SuccessCode, Next: p.next, End: p.end})}
}

// failed builds the final message of a page that a failure ended.
// Before the first object it is the same reply as for every other failed request.
// After objects have been sent, it also says where to go on: the client has those
// objects and must not be made to read them again.
func (p *page) failed(status int, description string) response {
	if p.sent == 0 {
		return failure(status, description)
	}
	return response{status: status, body: jsonBody(LineReadResponse{Error: description, Status: status, Next: p.next})}
}

// noLine builds the reply to a line read of a key that has no line object at all.
func noLine() response {
	return failure(ErrorCodeNotFound, "the line does not exist: no object was written under this key")
}

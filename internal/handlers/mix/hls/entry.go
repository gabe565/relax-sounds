package hls

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"gabe565.com/relax-sounds/internal/handlers/mix/stream"
	"gabe565.com/relax-sounds/internal/ring"
	"github.com/pocketbase/pocketbase/core"
)

// MaxSegments is the in-memory ring buffer depth. Older segments are dropped
// as new ones are pushed. Sized comfortably larger than ManifestWindow so the
// client always finds the segments it sees in the manifest.
const MaxSegments = 20

// ManifestWindow is how many segments appear in any single manifest response.
const ManifestWindow = 10

// startupSegments is how many segments must exist before a new entry is ready.
// The producer keeps bursting toward bufferAhead after that.
const startupSegments = 3

type Entry struct {
	Log     *slog.Logger
	UUID    string
	IP      string
	Preset  string
	Streams stream.Streams

	mu          sync.RWMutex
	buf         *ring.Buffer[*Segment]
	nextSeq     uint64
	closed      bool
	transferred atomic.Uint64

	ready  chan struct{} // closed once startupSegments have been produced
	pushed chan struct{} // closed and replaced each time a segment is pushed

	readyOnce sync.Once

	ctx     context.Context
	cancel  context.CancelFunc
	Created time.Time
}

// Segment is one HLS media segment — a complete, standalone MP3 file
// covering a fixed slice of mixed audio.
type Segment struct {
	Seq      uint64
	Duration time.Duration
	Bytes    []byte
	Created  time.Time
}

func NewEntry(e *core.RequestEvent, uuid, preset string) *Entry {
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	ip := e.RealIP()
	return &Entry{
		Log: slog.With(
			"userIP", ip,
			"userAgent", e.Request.UserAgent(),
			"url", e.Request.URL.String(),
			"id", uuid,
		),
		UUID:    uuid,
		IP:      ip,
		Preset:  preset,
		buf:     ring.New[*Segment](MaxSegments),
		nextSeq: initialSeq(now),
		ready:   make(chan struct{}),
		pushed:  make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
		Created: now,
	}
}

// initialSeq derives the first sequence number for a new entry from wall
// clock so sequences are monotonic across server restarts, cache evictions,
// and instance failovers. Paired with the producer's absolute pacing, the
// newest sequence at any moment depends only on the time, not on the entry.
func initialSeq(now time.Time) uint64 {
	//nolint:gosec // UnixNano() is positive for any post-1970 time
	return uint64(now.UnixNano() / int64(SegmentDuration()))
}

// seqStart is the wall-clock time at which seq's audio begins.
func seqStart(seq uint64) time.Time {
	//nolint:gosec // seq is derived from a post-1970 UnixNano
	return time.Unix(0, int64(seq)*int64(SegmentDuration()))
}

// Context returns a context that is canceled when the entry is closed.
func (e *Entry) Context() context.Context { return e.ctx }

// PushSegment writes a freshly encoded segment to the ring buffer, assigning
// the next sequence number. It returns the sequence the following segment
// will receive.
func (e *Entry) PushSegment(seg *Segment) uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	seg.Seq = e.nextSeq
	e.nextSeq++
	e.buf.Push(seg)
	close(e.pushed)
	e.pushed = make(chan struct{})
	if e.buf.Len() >= startupSegments {
		e.markReady()
	}
	return e.nextSeq
}

func (e *Entry) NextSeq() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.nextSeq
}

func (e *Entry) markReady() {
	e.readyOnce.Do(func() { close(e.ready) })
}

// GetSegment returns the segment with the given sequence number, or nil if
// it's no longer in the ring buffer (or hasn't been produced yet).
func (e *Entry) GetSegment(seq uint64) *Segment {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.getSegmentLocked(seq)
}

// WaitSegment returns the segment with the given sequence number, waiting for
// the producer if it hasn't been encoded yet.
func (e *Entry) WaitSegment(ctx context.Context, seq uint64) (*Segment, error) {
	if seq > initialSeq(time.Now().Add(bufferAhead+SegmentDuration())) {
		return nil, ErrSegmentUnavailable
	}
	for {
		e.mu.RLock()
		seg, next, pushed := e.getSegmentLocked(seq), e.nextSeq, e.pushed
		e.mu.RUnlock()
		switch {
		case seg != nil:
			return seg, nil
		case seq < next:
			return nil, ErrSegmentUnavailable
		}
		select {
		case <-pushed:
		case <-e.ctx.Done():
			return nil, ErrClosed
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (e *Entry) getSegmentLocked(seq uint64) *Segment {
	if e.buf.Len() == 0 {
		return nil
	}
	//nolint:gosec // buf.Len() is bounded by MaxSegments
	oldest := e.nextSeq - uint64(e.buf.Len())
	if seq < oldest || seq >= e.nextSeq {
		return nil
	}
	//nolint:gosec // (seq - oldest) is bounded by MaxSegments
	return e.buf.At(int(seq - oldest))
}

// WaitReady blocks until startupSegments have been produced, the caller's
// context is canceled, or the entry shuts down.
func (e *Entry) WaitReady(ctx context.Context) error {
	select {
	case <-e.ready:
		return nil
	case <-e.ctx.Done():
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Entry) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.cancel()
	e.mu.Unlock()

	return e.Streams.Close()
}

// AddTransferred increments the running total of bytes written to
// clients.
func (e *Entry) AddTransferred(n int64) {
	if n > 0 {
		e.transferred.Add(uint64(n))
	}
}

// TransferredBytes returns the running total of bytes written.
func (e *Entry) TransferredBytes() uint64 {
	return e.transferred.Load()
}

// ErrClosed is returned by operations that fail because the entry is shutting
// down. Producers use this to exit cleanly.
var ErrClosed = errors.New("hls: entry closed")

// ErrSegmentUnavailable is returned for segments that were evicted or are too
// far ahead to be produced.
var ErrSegmentUnavailable = errors.New("hls: segment unavailable")

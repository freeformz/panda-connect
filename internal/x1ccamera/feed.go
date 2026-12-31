// Package x1ccamera shares one on-demand live view of a printer camera between the viewers polling it.
//
// A Feed belongs to one verified printer session. It opens its source only for an explicit start, keeps a small buffer
// of recent access units and drops everything when the stream ends. It does not authorize anybody: the caller must do
// that before every Poll. It knows nothing about the camera protocol beyond the two errors that are never retried.
//
// Limits:
//   - one stream at a time, and the next one only after the previous source returned;
//   - a buffer of at most 120 units and 4 MiB, units of at most 512 KiB;
//   - at most 32 units and 512 KiB of payload per Poll;
//   - a stream ends after 3 s without a poll, or after 12 s without a decodable unit;
//   - after a failure other than authentication or pinning, a new stream is refused for 3 s.
//
// Poll never waits, so that it does not occupy a request slot: viewers pace themselves, every 150 to 250 ms.
//
// Viewers that fall out of the buffer resume at its latest key unit, or at the next one if it holds none. A viewer
// that is merely behind is not skipped ahead.
package x1ccamera

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/skaronator/panda-connect/internal/x1ccamera/rtsp"
)

const (
	maxUnitBytes   = 512 << 10
	maxBufferBytes = 4 << 20
	maxBufferUnits = 120
	maxBatchBytes  = maxUnitBytes // so that any buffered unit fits in a batch
	maxBatchUnits  = 32

	idleTimeout  = 3 * time.Second
	mediaTimeout = 12 * time.Second
	cooldown     = 3 * time.Second
)

// Failures returned by Poll, besides rtsp.ErrAuth, rtsp.ErrPin and the error of its context. They are fixed and never
// carry anything from the source.
var (
	// ErrBusy means the previous stream is still being torn down, so that no new one can be opened yet.
	ErrBusy = errors.New("x1c camera feed: busy")
	// ErrStale means the epoch or cursor does not belong to a live stream. Only an explicit start opens a new one.
	ErrStale = errors.New("x1c camera feed: stream ended; start again")
	// ErrUnavailable means the stream failed, or one failed too recently to try again.
	ErrUnavailable = errors.New("x1c camera feed: unavailable")
	// ErrClosed means the printer session of the feed ended. The feed cannot be used again.
	ErrClosed = errors.New("x1c camera feed: closed")
)

// Unit is one H.264 access unit.
type Unit struct {
	Data      []byte // Annex B, at most 512 KiB; shared between viewers once returned by Poll, so never modified
	Timestamp uint32 // 90 kHz
	Key       bool   // decodable without any earlier unit, including its parameter sets
}

// Batch is the answer to one Poll.
type Batch struct {
	Epoch string // names the stream; random, but not a credential
	After uint64 // cursor for the next poll: the sequence number of the last delivered unit
	Units []Unit // consecutive units, possibly none
	Reset bool   // Units does not continue from the given cursor: reset the decoder; Units[0] is a key
}

// Feed is the camera of one printer session. It is safe for concurrent use.
type Feed struct {
	parent context.Context
	source func(ctx context.Context, emit func(Unit) error) error

	mu      sync.Mutex // never held while calling source
	stream  *stream    // the latest one, live while its err is nil
	blocked error      // rtsp.ErrAuth or rtsp.ErrPin: no further attempts
	retryAt time.Time
}

// stream is one run of the source. Its mutable fields are guarded by Feed.mu.
type stream struct {
	epoch  string
	ctx    context.Context
	cancel context.CancelFunc

	err     error  // why it ended
	running bool   // the source has not returned yet
	units   []Unit // consecutive, the newest has sequence number last
	last    uint64
	size    int  // payload bytes in units
	needKey bool // deltas are undecodable until the next key
	polled  time.Time
	media   time.Time // of the latest buffered unit
}

// NewFeed returns an idle feed. Canceling parent ends it for good.
//
// source plays one stream, passing each access unit to emit in decoding order, until ctx is canceled or it fails. It
// runs on its own goroutine and must return promptly after cancellation, as no new stream is opened before it did. emit
// copies the data, never blocks on viewers, and returns an error once the source should stop. A unit that is empty or
// too large is dropped, the latter together with all deltas up to the next key.
//
// A source failure matching rtsp.ErrAuth or rtsp.ErrPin permanently blocks the feed.
func NewFeed(parent context.Context, source func(ctx context.Context, emit func(Unit) error) error) *Feed {
	return &Feed{parent: parent, source: source}
}

// Poll returns at once with the units following the cursor after of the stream epoch, which may be none. The caller
// must have authorized the viewer.
//
// An empty epoch with a zero cursor is an explicit start: it joins the live stream, also one whose source is still
// starting, or else opens one. Any other epoch only reads that stream and never opens one. Until a first key unit
// arrived the batch is empty and its cursor zero.
func (f *Feed) Poll(ctx context.Context, epoch string, after uint64) (Batch, error) {
	if err := ctx.Err(); err != nil {
		return Batch{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.join(epoch, after)
	if err != nil {
		return Batch{}, err
	}
	s.polled = time.Now()
	return s.batch(after), nil
}

// join returns the stream a poll reads, opening one only for an explicit start. f.mu must be held.
func (f *Feed) join(epoch string, after uint64) (*stream, error) {
	s := f.stream
	switch {
	case f.parent.Err() != nil:
		if s != nil {
			f.end(s, ErrClosed)
		}
		return nil, ErrClosed
	case epoch == "" && after != 0, epoch != "" && (s == nil || s.epoch != epoch):
		return nil, ErrStale
	case epoch != "" && s.err != nil:
		return nil, s.err
	case epoch != "" && after > s.last:
		return nil, ErrStale
	case s != nil && s.err == nil:
		return s, nil
	case f.blocked != nil:
		return nil, f.blocked
	case s != nil && s.running:
		return nil, ErrBusy
	case time.Now().Before(f.retryAt):
		return nil, ErrUnavailable
	}
	return f.open(), nil
}

// open starts a new stream. f.mu must be held and no source may be running.
func (f *Feed) open() *stream {
	ctx, cancel := context.WithCancel(f.parent)
	now := time.Now()
	s := &stream{epoch: rand.Text(), ctx: ctx, cancel: cancel, running: true, needKey: true, polled: now, media: now}
	f.stream = s
	go f.run(s)
	go f.watch(s)
	return s
}

// run plays s until its source returns.
func (f *Feed) run(s *stream) {
	err := f.source(s.ctx, func(unit Unit) error { return f.emit(s, unit) })
	f.mu.Lock()
	defer f.mu.Unlock()
	s.running = false
	// Latched even if the stream already ended for another reason.
	switch {
	case errors.Is(err, rtsp.ErrPin):
		f.blocked = rtsp.ErrPin
	case errors.Is(err, rtsp.ErrAuth):
		f.blocked = rtsp.ErrAuth
	}
	if f.blocked != nil {
		f.end(s, f.blocked)
	} else {
		f.end(s, ErrUnavailable)
	}
}

// watch ends s when its parent is canceled, nobody polls it or no media arrives. Deadlines only ever move later, so it
// sleeps until the earliest one and looks again, instead of resetting a timer for every unit.
func (f *Feed) watch(s *stream) {
	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
		case <-timer.C:
		}
		f.mu.Lock()
		now := time.Now()
		idle, stalled := s.polled.Add(idleTimeout), s.media.Add(mediaTimeout)
		switch {
		case s.ctx.Err() != nil:
			f.end(s, ErrClosed) // a no-op unless the parent was canceled
		case !now.Before(idle):
			f.end(s, ErrStale)
		case !now.Before(stalled):
			f.end(s, ErrUnavailable)
		}
		ended := s.err != nil
		f.mu.Unlock()
		if ended {
			return
		}
		timer.Reset(min(idle.Sub(now), stalled.Sub(now)))
	}
}

// end discards the buffer of s and cancels its source, once. f.mu must be held.
func (f *Feed) end(s *stream, err error) {
	if s.err != nil {
		return
	}
	if f.parent.Err() != nil {
		err = ErrClosed
	}
	if err == ErrUnavailable {
		f.retryAt = time.Now().Add(cooldown)
	}
	s.err, s.units, s.size = err, nil, 0
	s.cancel()
}

// emit buffers one unit of s.
func (f *Feed) emit(s *stream, unit Unit) error {
	oversized := len(unit.Data) > maxUnitBytes
	if !oversized {
		unit.Data = bytes.Clone(unit.Data) // the buffer bound must not depend on what else the source's slice holds
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := s.ctx.Err(); err != nil { // canceled when the stream ends
		return err
	}
	switch {
	case oversized:
		s.needKey = true
	case len(unit.Data) == 0 || s.needKey && !unit.Key:
	default:
		s.needKey = false
		s.units = append(s.units, unit)
		s.last++
		s.size += len(unit.Data)
		for len(s.units) > maxBufferUnits || s.size > maxBufferBytes {
			s.size -= len(s.units[0].Data)
			s.units[0] = Unit{} // release the data
			s.units = s.units[1:]
		}
		s.media = time.Now()
	}
	return nil
}

// batch returns what a viewer at the cursor after gets now. after must not exceed s.last.
func (s *stream) batch(after uint64) Batch {
	batch := Batch{Epoch: s.epoch, After: after}
	first := s.last - uint64(len(s.units)) + 1
	var start int
	if after == 0 || after+1 < first { // a new viewer, or one that lost units
		for start = len(s.units) - 1; start >= 0 && !s.units[start].Key; start-- {
		}
		if start < 0 {
			return batch
		}
		batch.Reset = true
	} else {
		start = int(after + 1 - first)
	}
	size := 0
	for _, unit := range s.units[start:] {
		if size += len(unit.Data); len(batch.Units) == maxBatchUnits || size > maxBatchBytes {
			break
		}
		batch.Units = append(batch.Units, unit)
		batch.After = first + uint64(start+len(batch.Units)) - 1
	}
	return batch
}

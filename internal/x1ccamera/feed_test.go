package x1ccamera

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/skaronator/panda-connect/internal/x1ccamera/rtsp"
)

// The tests run in synctest bubbles: time is simulated, and a goroutine the feed leaks fails the test.

// pace is how often a viewer polls.
const pace = 200 * time.Millisecond

// run is one opening of the synthetic source.
type run struct {
	ctx    context.Context
	emit   func(Unit) error
	finish chan error // makes the source return
}

type fake struct {
	mu     sync.Mutex
	runs   []*run
	linger chan struct{} // if set, a canceled source does not return before it is closed
}

func (f *fake) source(ctx context.Context, emit func(Unit) error) error {
	r := &run{ctx: ctx, emit: emit, finish: make(chan error, 1)}
	f.mu.Lock()
	f.runs = append(f.runs, r)
	linger := f.linger
	f.mu.Unlock()
	select {
	case err := <-r.finish:
		return err
	case <-ctx.Done():
		if linger != nil {
			<-linger
		}
		return ctx.Err()
	}
}

// opened returns how often the source ran and the latest run.
func (f *fake) opened() (int, *run) {
	synctest.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.runs) == 0 {
		return 0, nil
	}
	return len(f.runs), f.runs[len(f.runs)-1]
}

func bubble(t *testing.T, test func(t *testing.T, feed *Feed, src *fake, cancel context.CancelFunc)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		src := &fake{}
		test(t, NewFeed(ctx, src.source), src, cancel)
	})
}

func poll(t *testing.T, feed *Feed, epoch string, after uint64) Batch {
	t.Helper()
	batch, err := feed.Poll(t.Context(), epoch, after)
	if err != nil {
		t.Fatalf("Poll(%q, %d): %v", epoch, after, err)
	}
	return batch
}

func wantError(t *testing.T, feed *Feed, epoch string, after uint64, want error) {
	t.Helper()
	batch, err := feed.Poll(t.Context(), epoch, after)
	// Identity, not errors.Is: nothing of the source may be wrapped in.
	if err != want || batch.Epoch != "" || batch.Units != nil {
		t.Fatalf("Poll(%q, %d) = %+v, %v; want %v", epoch, after, batch, err, want)
	}
}

// start opens a stream and returns its epoch and source run.
func start(t *testing.T, feed *Feed, src *fake) (string, *run) {
	t.Helper()
	before, _ := src.opened()
	batch := poll(t, feed, "", 0)
	count, r := src.opened()
	if count != before+1 || batch.Epoch == "" || batch.After != 0 || batch.Units != nil || batch.Reset {
		t.Fatalf("start: %d runs after %d, batch %+v", count, before, batch)
	}
	return batch.Epoch, r
}

func key(data string) Unit   { return Unit{Data: []byte(data), Key: true} }
func delta(data string) Unit { return Unit{Data: []byte(data)} }

func emit(t *testing.T, r *run, units ...Unit) {
	t.Helper()
	for _, unit := range units {
		if err := r.emit(unit); err != nil {
			t.Fatalf("emit: %v", err)
		}
	}
}

func payloads(batch Batch) string {
	var all []string
	for _, unit := range batch.Units {
		all = append(all, string(unit.Data))
	}
	return strings.Join(all, " ")
}

func want(t *testing.T, batch Batch, data string, after uint64, reset bool) {
	t.Helper()
	if payloads(batch) != data || batch.After != after || batch.Reset != reset {
		t.Fatalf("batch %q after %d reset %t; want %q after %d reset %t",
			payloads(batch), batch.After, batch.Reset, data, after, reset)
	}
}

func TestKeyWaitWithoutBlocking(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		if count, _ := src.opened(); count != 0 {
			t.Fatal("opened without a start")
		}
		began := time.Now()
		epoch, r := start(t, feed, src)
		emit(t, r, delta("early"), Unit{Key: true})
		want(t, poll(t, feed, epoch, 0), "", 0, false)
		if waited := time.Since(began); waited != 0 {
			t.Fatalf("waited %v", waited)
		}

		emit(t, r, Unit{Data: []byte("k1"), Timestamp: 3000, Key: true})
		batch := poll(t, feed, epoch, 0)
		want(t, batch, "k1", 1, true)
		if batch.Epoch != epoch || batch.Units[0].Timestamp != 3000 {
			t.Fatalf("%+v", batch)
		}
		emit(t, r, delta("d2"), delta("d3"))
		began = time.Now()
		want(t, poll(t, feed, epoch, 1), "d2 d3", 3, false)
		idle := poll(t, feed, epoch, 3)
		want(t, idle, "", 3, false)
		if idle.Epoch != epoch || time.Since(began) != 0 {
			t.Fatalf("after %v: %+v", time.Since(began), idle)
		}
		want(t, poll(t, feed, epoch, 2), "d3", 3, false) // a repeated request
	})
}

func TestEmitCopiesData(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		epoch, r := start(t, feed, src)
		data := []byte("k1")
		emit(t, r, Unit{Data: data, Key: true})
		copy(data, "xx")
		want(t, poll(t, feed, epoch, 0), "k1", 1, true)
	})
}

func TestViewersShareOneStream(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		// Starts that race each other, or arrive while the source is still starting, all get the same stream.
		epochs := make(chan string, 16)
		var group sync.WaitGroup
		for range cap(epochs) {
			group.Go(func() {
				batch, err := feed.Poll(t.Context(), "", 0)
				if err != nil {
					t.Error(err)
				}
				epochs <- batch.Epoch
			})
		}
		group.Wait()
		epoch := <-epochs
		for range cap(epochs) - 1 {
			if other := <-epochs; other != epoch || epoch == "" {
				t.Fatalf("epochs %q and %q", epoch, other)
			}
		}
		count, r := src.opened()
		if count != 1 {
			t.Fatalf("%d runs", count)
		}
		emit(t, r, key("k1"))
		want(t, poll(t, feed, epoch, 0), "k1", 1, true)
		want(t, poll(t, feed, "", 0), "k1", 1, true)
		if count, _ := src.opened(); count != 1 {
			t.Fatalf("%d runs", count)
		}
	})
}

func TestGapRecovery(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		epoch, r := start(t, feed, src)
		emit(t, r, key("k1"), delta("d2"))
		want(t, poll(t, feed, epoch, 0), "k1 d2", 2, true)

		// Push the only key out of the buffer: a lagging or new viewer must wait for the next one.
		for i := 3; i <= maxBufferUnits+10; i++ {
			emit(t, r, delta(fmt.Sprintf("d%d", i)))
		}
		want(t, poll(t, feed, epoch, 2), "", 2, false)
		want(t, poll(t, feed, "", 0), "", 0, false)

		// A viewer that only just kept its place decodes the deltas without their evicted key.
		oldest := uint64(11)
		batch := poll(t, feed, epoch, oldest-1)
		if batch.Reset || string(batch.Units[0].Data) != "d11" || batch.After != 42 {
			t.Fatalf("batch %q after %d", payloads(batch), batch.After)
		}

		emit(t, r, key("k131"), delta("d132"), key("k133"), delta("d134"))
		want(t, poll(t, feed, epoch, 2), "k133 d134", 134, true)
		want(t, poll(t, feed, "", 0), "k133 d134", 134, true)
		// One that did not lose anything is not skipped ahead.
		want(t, poll(t, feed, epoch, 129), "d130 k131 d132 k133 d134", 134, false)
	})
}

func TestBatchBounds(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		epoch, r := start(t, feed, src)
		emit(t, r, key("k"))
		for range maxBatchUnits + 5 {
			emit(t, r, delta("d"))
		}
		batch := poll(t, feed, epoch, 0)
		if len(batch.Units) != maxBatchUnits || batch.After != maxBatchUnits {
			t.Fatalf("%d units after %d", len(batch.Units), batch.After)
		}
		batch = poll(t, feed, epoch, batch.After)
		if len(batch.Units) != 6 || batch.After != maxBatchUnits+6 {
			t.Fatalf("%d units after %d", len(batch.Units), batch.After)
		}

		large := Unit{Data: make([]byte, maxBatchBytes/2), Key: true}
		full := Unit{Data: make([]byte, maxUnitBytes), Key: true}
		emit(t, r, large, large, large, full)
		for _, count := range []int{2, 1, 1} {
			next := poll(t, feed, epoch, batch.After)
			if len(next.Units) != count {
				t.Fatalf("%d units, want %d", len(next.Units), count)
			}
			batch = next
		}
	})
}

func TestBufferBounds(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		epoch, r := start(t, feed, src)
		check := func(units int) {
			t.Helper()
			feed.mu.Lock()
			defer feed.mu.Unlock()
			size := 0
			for _, unit := range feed.stream.units {
				size += len(unit.Data)
			}
			if len(feed.stream.units) != units || size != feed.stream.size || size > maxBufferBytes {
				t.Fatalf("%d units, %d bytes, counted %d", len(feed.stream.units), size, feed.stream.size)
			}
		}
		for range 3 * maxBufferUnits {
			emit(t, r, key("k"))
		}
		check(maxBufferUnits)
		full := Unit{Data: make([]byte, maxUnitBytes), Key: true}
		for range 50 {
			emit(t, r, full)
		}
		check(maxBufferBytes / maxUnitBytes)
		want(t, poll(t, feed, epoch, 3*maxBufferUnits+49), string(full.Data), 3*maxBufferUnits+50, false)
	})
}

func TestOversizedUnitWaitsForKey(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		epoch, r := start(t, feed, src)
		emit(t, r, key("k1"), delta("d2"))
		emit(t, r, Unit{Data: make([]byte, maxUnitBytes+1)}, delta("broken"), delta("broken"))
		want(t, poll(t, feed, epoch, 0), "k1 d2", 2, true)
		emit(t, r, key("k3"), delta("d4"))
		want(t, poll(t, feed, epoch, 2), "k3 d4", 4, false)
	})
}

func TestStaleRequestsNeverOpen(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		wantError(t, feed, "unknown", 0, ErrStale)
		wantError(t, feed, "", 1, ErrStale)
		if count, _ := src.opened(); count != 0 {
			t.Fatal("opened")
		}
		epoch, r := start(t, feed, src)
		emit(t, r, key("k1"))
		wantError(t, feed, "unknown", 0, ErrStale)
		wantError(t, feed, "", 1, ErrStale)
		wantError(t, feed, epoch, 2, ErrStale)

		// None of these counts as a viewer.
		time.Sleep(idleTimeout - time.Second)
		wantError(t, feed, epoch, 2, ErrStale)
		time.Sleep(time.Second)
		synctest.Wait()
		if r.ctx.Err() == nil {
			t.Fatal("not closed")
		}
		wantError(t, feed, epoch, 1, ErrStale)
		if count, _ := src.opened(); count != 1 {
			t.Fatalf("%d runs", count)
		}
	})
}

func TestIdleClose(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		// Also while the source is still dialing, counting from the end of the last poll.
		epoch, r := start(t, feed, src)
		time.Sleep(idleTimeout - time.Nanosecond)
		synctest.Wait()
		if r.ctx.Err() != nil {
			t.Fatal("closed early")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if r.ctx.Err() == nil {
			t.Fatal("not closed")
		}
		wantError(t, feed, epoch, 0, ErrStale)

		// No cooldown, and polling keeps a stream open.
		next, r := start(t, feed, src)
		if next == epoch {
			t.Fatal("epoch reused")
		}
		after := uint64(0)
		for range 20 {
			emit(t, r, key("k"))
			after = poll(t, feed, next, after).After
			time.Sleep(idleTimeout - time.Second)
		}
		if r.ctx.Err() != nil || after != 20 {
			t.Fatalf("after %d: %v", after, r.ctx.Err())
		}
	})
}

func TestMediaTimeout(t *testing.T) {
	for _, withKey := range []bool{false, true} {
		t.Run(fmt.Sprint(withKey), func(t *testing.T) {
			bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
				epoch, r := start(t, feed, src)
				began := time.Now() // when the stream was opened
				after := uint64(0)
				if withKey {
					time.Sleep(2 * time.Second)
					emit(t, r, key("k"))
					began = time.Now()
					after = poll(t, feed, epoch, 0).After
				}
				for {
					// Neither an empty unit nor a delta without a key is media. Errors only mean the stream just ended.
					_ = r.emit(delta(""))
					if !withKey {
						_ = r.emit(delta("undecodable"))
					}
					if _, err := feed.Poll(t.Context(), epoch, after); err != nil {
						if err != ErrUnavailable {
							t.Fatal(err)
						}
						break
					}
					if time.Since(began) > mediaTimeout+pace {
						t.Fatal("no timeout")
					}
					time.Sleep(pace)
				}
				if elapsed := time.Since(began); elapsed < mediaTimeout || elapsed > mediaTimeout+pace {
					t.Fatalf("after %v", elapsed)
				}
				synctest.Wait()
				if r.ctx.Err() == nil || r.emit(key("late")) == nil {
					t.Fatal("source not canceled")
				}
				wantError(t, feed, "", 0, ErrUnavailable)
			})
		})
	}
}

func TestFailureCoolsDownAndHidesDetails(t *testing.T) {
	secretError := errors.New("dial 192.168.1.9 with code 12345678")
	for name, failure := range map[string]error{"error": secretError, "end": nil, "rtsp": rtsp.ErrProtocol} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
				epoch, r := start(t, feed, src)
				emit(t, r, key("old"))
				r.finish <- failure
				synctest.Wait()
				wantError(t, feed, epoch, 0, ErrUnavailable) // the buffer is gone with the stream
				time.Sleep(cooldown - time.Nanosecond)
				wantError(t, feed, "", 0, ErrUnavailable)
				if count, _ := src.opened(); count != 1 {
					t.Fatalf("%d runs: retried", count)
				}
				time.Sleep(time.Nanosecond)
				wantError(t, feed, epoch, 0, ErrUnavailable)
				if count, _ := src.opened(); count != 1 {
					t.Fatalf("%d runs: a stale request reconnected", count)
				}
				next, _ := start(t, feed, src)
				wantError(t, feed, epoch, 0, ErrStale)
				want(t, poll(t, feed, next, 0), "", 0, false)
			})
		})
	}
}

func TestAuthAndPinBlockForever(t *testing.T) {
	for _, sentinel := range []error{rtsp.ErrAuth, rtsp.ErrPin} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
				epoch, r := start(t, feed, src)
				r.finish <- fmt.Errorf("secret detail: %w", sentinel)
				synctest.Wait()
				wantError(t, feed, epoch, 0, sentinel)
				time.Sleep(time.Hour)
				wantError(t, feed, "", 0, sentinel)
				if count, _ := src.opened(); count != 1 {
					t.Fatalf("%d runs", count)
				}
			})
		})
	}
}

func TestLateAuthFailureStillBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		runs := 0
		feed := NewFeed(t.Context(), func(ctx context.Context, _ func(Unit) error) error {
			runs++
			<-ctx.Done()
			<-release
			return rtsp.ErrPin
		})
		epoch := poll(t, feed, "", 0).Epoch
		time.Sleep(idleTimeout)
		synctest.Wait()
		wantError(t, feed, "", 0, ErrBusy)
		close(release)
		synctest.Wait()
		wantError(t, feed, epoch, 0, ErrStale)
		wantError(t, feed, "", 0, rtsp.ErrPin)
		if runs != 1 {
			t.Fatalf("%d runs", runs)
		}
	})
}

func TestNoDoubleOpenDuringTeardown(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		src.linger = make(chan struct{})
		epoch, old := start(t, feed, src)
		emit(t, old, key("old"))
		time.Sleep(idleTimeout)
		synctest.Wait()

		var group sync.WaitGroup
		for range 8 {
			group.Go(func() {
				if _, err := feed.Poll(t.Context(), "", 0); err != ErrBusy {
					t.Error(err)
				}
			})
		}
		group.Wait()
		if count, _ := src.opened(); count != 1 {
			t.Fatalf("%d runs", count)
		}
		if old.emit(key("stale")) == nil {
			t.Fatal("emit accepted after the end")
		}
		close(src.linger)
		synctest.Wait()

		next, r := start(t, feed, src)
		if next == epoch {
			t.Fatal("epoch reused")
		}
		if old.emit(key("stale")) == nil {
			t.Fatal("emit of an old run accepted")
		}
		want(t, poll(t, feed, next, 0), "", 0, false)
		emit(t, r, key("new"))
		want(t, poll(t, feed, next, 0), "new", 1, true)
		wantError(t, feed, epoch, 1, ErrStale)
	})
}

func TestParentCancellation(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, cancel context.CancelFunc) {
		src.linger = make(chan struct{})
		epoch, r := start(t, feed, src)
		emit(t, r, key("k1"))
		cancel()
		wantError(t, feed, epoch, 0, ErrClosed) // at once, before anything else noticed
		synctest.Wait()
		if r.ctx.Err() == nil || r.emit(key("late")) == nil {
			t.Fatal("source not canceled")
		}
		wantError(t, feed, epoch, 0, ErrClosed) // buffered data is not served, even before the source returned
		wantError(t, feed, "", 0, ErrClosed)
		feed.mu.Lock()
		if feed.stream.units != nil {
			t.Error("buffer kept")
		}
		feed.mu.Unlock()
		close(src.linger)
		time.Sleep(time.Hour)
		wantError(t, feed, "", 0, ErrClosed)
		if count, _ := src.opened(); count != 1 {
			t.Fatalf("%d runs", count)
		}
	})
}

func TestCancellationWithoutPolls(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, cancel context.CancelFunc) {
		_, r := start(t, feed, src)
		emit(t, r, key("k1"))
		cancel()
		synctest.Wait()
		feed.mu.Lock()
		defer feed.mu.Unlock()
		if feed.stream.err != ErrClosed || feed.stream.units != nil || feed.stream.running {
			t.Fatalf("%+v", feed.stream)
		}
	})
}

func TestPollCancellation(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := feed.Poll(canceled, "", 0); err != context.Canceled {
			t.Fatal(err)
		}
		if count, _ := src.opened(); count != 0 {
			t.Fatal("opened for a canceled request")
		}

		epoch, r := start(t, feed, src)
		if _, err := feed.Poll(canceled, epoch, 0); err != context.Canceled {
			t.Fatal(err)
		}
		if r.ctx.Err() != nil {
			t.Fatal("a viewer's cancellation ended the stream")
		}
		emit(t, r, key("k1"))
		want(t, poll(t, feed, epoch, 0), "k1", 1, true)
	})
}

// TestConcurrentReaders checks under load that every viewer only ever gets units it can decode.
func TestConcurrentReaders(t *testing.T) {
	bubble(t, func(t *testing.T, feed *Feed, src *fake, _ context.CancelFunc) {
		epoch, r := start(t, feed, src)
		const total = 2000
		var group sync.WaitGroup
		group.Go(func() {
			for i := 1; i <= total; i++ {
				// The timestamp equals the sequence number the unit gets.
				if err := r.emit(Unit{Data: []byte{1}, Timestamp: uint32(i), Key: i%50 == 1}); err != nil {
					t.Error(err)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
		// One viewer keeps up, the other falls out of the buffer again and again.
		for _, pause := range []time.Duration{50 * time.Millisecond, 2 * time.Second} {
			group.Go(func() {
				after, resets := uint64(0), 0
				for after < total-maxBufferUnits {
					batch, err := feed.Poll(t.Context(), epoch, after)
					if err != nil {
						t.Error(err)
						return
					}
					if batch.Reset {
						resets++
						if !batch.Units[0].Key {
							t.Error("reset without a key")
						}
					} else if len(batch.Units) > 0 && uint64(batch.Units[0].Timestamp) != after+1 {
						t.Error("gap without a reset")
					}
					consecutive := slices.IsSortedFunc(batch.Units, func(a, b Unit) int {
						return int(a.Timestamp) - int(b.Timestamp)
					})
					if len(batch.Units) > 0 {
						first, last := batch.Units[0].Timestamp, batch.Units[len(batch.Units)-1].Timestamp
						if !consecutive || int(last-first) != len(batch.Units)-1 || batch.After != uint64(last) {
							t.Error("inconsistent batch")
						}
						after = batch.After
					}
					time.Sleep(pause)
				}
				if pause < time.Second && resets != 1 || pause >= time.Second && resets < 2 {
					t.Errorf("%d resets at %v", resets, pause)
				}
			})
		}
		group.Wait()
	})
}

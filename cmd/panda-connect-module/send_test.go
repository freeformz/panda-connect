package main

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/driverwire"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

type sendTestDriver struct{ session *sendTestSession }

func (sendTestDriver) Baseline() connectorapi.Set { return nil }

func (d sendTestDriver) Connect(context.Context, connectorapi.Endpoint, connectorapi.Set) (connectorapi.Session, error) {
	return d.session, nil
}

type sendTestSession struct {
	started chan struct{}
	stopped chan error
	state   chan connectorapi.StatePatch

	waitForCancel bool
	closeOnce     sync.Once
}

func newSendTestSession(waitForCancel bool) *sendTestSession {
	return &sendTestSession{
		started:       make(chan struct{}),
		stopped:       make(chan error, 1),
		state:         make(chan connectorapi.StatePatch),
		waitForCancel: waitForCancel,
	}
}

func (s *sendTestSession) Identity() connectorapi.Identity          { return connectorapi.Identity{} }
func (s *sendTestSession) Capabilities() (connectorapi.Set, uint64) { return nil, 0 }
func (s *sendTestSession) Do(ctx context.Context, _ connectorapi.Command) (connectorapi.Result, error) {
	err := s.wait(ctx)
	return connectorapi.Result{OK: err == nil}, err
}
func (s *sendTestSession) State() <-chan connectorapi.StatePatch { return s.state }

func (s *sendTestSession) Close() error {
	s.closeOnce.Do(func() { close(s.state) })

	return nil
}

func (s *sendTestSession) Send(ctx context.Context, _ connectorapi.Upload) error {
	return s.wait(ctx)
}

func (s *sendTestSession) wait(ctx context.Context) error {
	close(s.started)
	if !s.waitForCancel {
		return nil
	}

	<-ctx.Done()
	s.stopped <- ctx.Err()

	return ctx.Err()
}

type sendTestContent struct{}

func (sendTestContent) Size() int64 { return 0 }
func (sendTestContent) Open(context.Context, int64) (io.ReadCloser, error) {
	return io.NopCloser(&emptyReader{}), nil
}

type emptyReader struct{}

func (*emptyReader) Read([]byte) (int, error) { return 0, io.EOF }

type sendWire struct {
	host    *wirerpc.Conn
	child   *wirerpc.Conn
	client  *driverwire.Client
	module  *driverwire.Module
	session *sendTestSession
	ctx     context.Context
	stop    context.CancelFunc
	hostD   chan error
	childD  chan error
}

func newSendWire(t *testing.T, waitForCancel bool) *sendWire {
	t.Helper()

	ctx, stop := context.WithCancel(t.Context())
	hostEnd, childEnd := net.Pipe()
	client := driverwire.NewClient()
	host, err := wirerpc.NewConn(hostEnd, wirerpc.Options{Role: wirerpc.RoleHost, Methods: client.Handlers()})
	if err != nil {
		t.Fatal(err)
	}
	session := newSendTestSession(waitForCancel)
	module := driverwire.NewModule(nil, nil)
	if err := module.Use(sendTestDriver{session: session}); err != nil {
		t.Fatal(err)
	}
	methods := module.Handlers()
	methods[driverwire.MethodSend] = cancelOnStreamEnd(methods[driverwire.MethodSend])
	methods[driverwire.MethodDo] = cancelOnStreamEnd(methods[driverwire.MethodDo])
	child, err := wirerpc.NewConn(childEnd, wirerpc.Options{Role: wirerpc.RoleChild, Methods: methods})
	if err != nil {
		t.Fatal(err)
	}
	wire := &sendWire{
		host: host, child: child, client: client, module: module, session: session, ctx: ctx, stop: stop,
		hostD: make(chan error, 1), childD: make(chan error, 1),
	}
	go func() { wire.hostD <- host.Serve(ctx) }()
	go func() { wire.childD <- child.Serve(ctx) }()
	t.Cleanup(func() {
		stop()
		_ = host.Close()
		_ = child.Close()
		module.Close()
		<-wire.hostD
		<-wire.childD
	})

	return wire
}

func connectSendTest(t *testing.T, wire *sendWire) connectorapi.Transfers {
	t.Helper()
	session, err := wire.client.Connect(wire.ctx, wire.host, wire.host.Done(), connectorapi.Endpoint{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	transfers, ok := session.(connectorapi.Transfers)
	if !ok {
		t.Fatal("connected session has no transfers")
	}

	return transfers
}

func TestSendCancellationEndsTheStockCallStream(t *testing.T) {
	wire := newSendWire(t, true)
	transfers := connectSendTest(t, wire)
	ctx, cancel := context.WithCancel(wire.ctx)
	done := make(chan error, 1)
	go func() {
		done <- transfers.Send(ctx, connectorapi.Upload{Content: sendTestContent{}})
	}()

	select {
	case <-wire.session.started:
	case <-time.After(time.Second):
		t.Fatal("send did not start")
	}
	cancel()

	select {
	case err := <-wire.session.stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("module send context = %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("module send did not observe host stream end")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("host send succeeded after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("host send did not return")
	}
}

func TestSendSuccessDoesNotWaitForTheCallStream(t *testing.T) {
	wire := newSendWire(t, false)
	transfers := connectSendTest(t, wire)

	done := make(chan error, 1)
	go func() {
		done <- transfers.Send(wire.ctx, connectorapi.Upload{Content: sendTestContent{}})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("send = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("successful send waited for the call stream to end")
	}
}

func TestCommandCallStream(t *testing.T) {
	for _, abandon := range []bool{false, true} {
		wire := newSendWire(t, abandon)
		session, err := wire.client.Connect(wire.ctx, wire.host, wire.host.Done(), connectorapi.Endpoint{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(wire.ctx, 2*time.Second)
		done := make(chan error, 1)
		go func() {
			result, err := session.Do(ctx, connectorapi.Command{Verb: "core.command.send_state_info"})
			if err == nil && !result.OK {
				err = errors.New("command refused")
			}
			done <- err
		}()
		select {
		case <-wire.session.started:
		case <-ctx.Done():
			cancel()
			t.Fatal("command did not start")
		}
		if abandon {
			cancel()
			select {
			case err := <-wire.session.stopped:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("driver.do cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("module did not notice abandoned command")
			}
		}
		err = <-done
		cancel()
		if (err != nil) != abandon {
			t.Fatalf("abandon=%v, host error=%v", abandon, err)
		}
	}
}

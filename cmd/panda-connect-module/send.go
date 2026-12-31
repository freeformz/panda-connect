package main

import (
	"context"

	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

// sendWithCancellation adapts driver.send to the beta.4 wire contract. The
// request context is not canceled when a peer abandons a call, but the peer
// does end the call stream. driver.send has no request payload on that stream;
// its content arrives on separate driver.content streams, so any stream data
// is also an unambiguous cancellation signal.
func sendWithCancellation(handler wirerpc.Handler) wirerpc.Handler {
	return func(ctx context.Context, call wirerpc.Call) (any, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		go func() {
			var one [1]byte
			n, err := call.Stream.Read(one[:])
			if n > 0 || err != nil {
				cancel()
			}
		}()

		return handler(ctx, call)
	}
}

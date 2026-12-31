package main

import (
	"context"

	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

// cancelOnStreamEnd adapts driver.do and driver.send to beta.4. Their request context is not canceled when a peer
// abandons a call, but the peer does end the call stream. Neither accepts payload on that stream: driver.send uses
// separate driver.content streams. Cancellation after a publish cannot undo the command.
func cancelOnStreamEnd(handler wirerpc.Handler) wirerpc.Handler {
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

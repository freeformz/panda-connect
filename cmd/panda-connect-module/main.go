// Command panda-connect-module monitors Bambu Lab X1 Carbon printers as an out-of-process Prusa Connect driver.
// It offers opt-in SD card browsing and uploads over sdk/driverwire and a live camera view over sdk/routesapi.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/prusa3d/prusa-connect/sdk/wire"
	"github.com/skaronator/panda-connect/internal/bambu"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log); err != nil {
		log.Error("panda-connect module exited with error", "error", err)
		os.Exit(1)
	}
}

// run writes the handshake on standard output and serves the host on standard input and output.
func run(ctx context.Context, log *slog.Logger) error {
	line, err := wire.Handshake{
		Protocol: wire.ProtocolMajor, MinMinor: wire.MinMinor, MaxMinor: wire.MaxMinor, Address: wire.StdioAddress,
	}.Line()
	if err != nil {
		return fmt.Errorf("render the handshake: %w", err)
	}
	if _, err = os.Stdout.WriteString(line); err != nil {
		return fmt.Errorf("write the handshake: %w", err)
	}
	return serve(ctx, stdio{}, bambu.NewX1CCameras(nil), log)
}

// stdio is the channel to the host: what it writes arrives on standard input, and what the module writes leaves on
// standard output.
type stdio struct{}

func (stdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdio) Close() error                { return os.Stdin.Close() }

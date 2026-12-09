package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Besi97/cairn-backup/cli/internal/buildinfo"
	"github.com/Besi97/cairn-backup/cli/internal/cancellation"
	"github.com/Besi97/cairn-backup/cli/internal/cli"
	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
)

// version is overridden with -ldflags for versioned builds.
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	buildinfo.Version = version
	ctx, stop := signalContext()
	defer stop()
	if len(os.Args) == 2 && os.Args[1] == "__docker-volume-helper" {
		return dockerhelper.RunInside(ctx, os.Stdin, os.Stdout)
	}
	return cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, version)
}

func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	finished := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case sig := <-signals:
			cancel(cancellation.Signal(sig.(syscall.Signal)))
		case <-finished:
		}
	}()
	return ctx, func() {
		signal.Stop(signals)
		close(finished)
		cancel(nil)
		<-done
	}
}

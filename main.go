// Command nimbusdb is the NimbusDb server.
package main

import (
	"NimbusDb/app"
	"context"
	_ "embed"
	"os"
	"os/signal"
	"syscall"
)

//go:embed banner.txt
var banner string

// exit ends the process. It is a variable only so that the test of main can replace it.
//
//nolint:gochecknoglobals // the only way to cover main in a unit test
var exit = os.Exit

// main runs NimbusDb until it receives SIGINT or SIGTERM and exits with the code of app.Run.
// Everything else lives in package app, where it can be tested.
func main() {
	ctx, stop := shutdownContext()
	code := app.Run(ctx, os.Args[1:], banner, os.Stdout)
	stop()
	exit(code)
}

// shutdownContext returns a context that ends with the first SIGINT or SIGTERM.
// From then on the two signals are handled the default way again, so that a second
// one ends the process at once instead of being swallowed during a slow shutdown.
//
// return:
//   - context.Context: Ends with the first signal
//   - context.CancelFunc: Restores the default handling of the signals; call it when done
func shutdownContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

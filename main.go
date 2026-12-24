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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := app.Run(ctx, os.Args[1:], banner, os.Stdout)
	stop()
	exit(code)
}

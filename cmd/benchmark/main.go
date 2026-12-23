// Command benchmark runs reproducible dataset and performance-benchmark
// infrastructure. Smoke reports are explicitly not acceptance evidence.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/sempeters/i18n/benchmark/commands"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(commands.Main(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

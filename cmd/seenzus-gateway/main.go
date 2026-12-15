package main

import (
	"context"
	"github.com/neuron-future/seenzus-gateway/internal/cli"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "__launcher" || os.Args[1] == "__launch-daemon") {
		os.Exit(installer.LaunchDaemon())
	}
	if handled, err := installer.ServiceMain(); handled {
		if err != nil {
			os.Exit(4)
		}
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	os.Exit(cli.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

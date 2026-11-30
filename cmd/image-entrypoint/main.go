// The image keeps /manager as its stable command, including for old manifests.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/yanet-platform/yanet-operator/internal/credentials"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "credential-sync" {
		// Replace this process so the controller and policy sync keep PID 1
		// and receive signals exactly as before.
		//nolint:gosec // G204: fixed image binary; no shell or PATH lookup.
		if err := syscall.Exec("/manager-controller", os.Args, os.Environ()); err != nil { // #nosec G204 G702 -- Only the original launch inputs are forwarded.
			fmt.Fprintln(os.Stderr, "manager startup failed:", err)
			os.Exit(1)
		}
		return
	}

	// Match the controller-runtime CLI shutdown contract without importing it.
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		cancel()
		<-signals
		os.Exit(1)
	}()
	if err := credentials.Run(ctx, os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "credential-sync failed:", err)
		os.Exit(1)
	}
}

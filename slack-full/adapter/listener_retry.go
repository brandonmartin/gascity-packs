package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"syscall"
	"time"
)

// gc allows five seconds for internal health. Public binding continues
// after internal readiness so reload can release the previous public port.
const (
	listenerWaitLimit     = 30 * time.Second
	listenerRetryInterval = 100 * time.Millisecond
)

func bindInternalListener(ctx context.Context, address, socket string, limit, interval time.Duration) (net.Listener, error) {
	if socket != "" {
		return listenUDS(socket)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return listenTCPWithRetry(ctx, address, interval)
}

func listenTCPWithRetry(ctx context.Context, address string, interval time.Duration) (net.Listener, error) {
	var config net.ListenConfig
	waiting := false
	for {
		if err := ctx.Err(); err != nil {
			if waiting {
				log.Printf("listener %s wait ended: %v", address, err)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("address %s still in use after wait: %w", address, err)
			}
			return nil, err
		}
		listener, err := config.Listen(ctx, "tcp", address)
		if err == nil {
			return listener, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			if waiting {
				log.Printf("listener %s wait ended: %v", address, err)
			}
			return nil, err
		}
		if !waiting {
			log.Printf("listener %s is in use; waiting for it to be released", address)
			waiting = true
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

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

// gc's proxy_process readiness deadline is five seconds from process spawn.
// Both TCP binds share this budget, leaving time for startup and health checks.
const (
	listenerWaitLimit     = 3 * time.Second
	listenerRetryInterval = 100 * time.Millisecond
)

func bindAdapterListeners(ctx context.Context, public, internal, socket string, limit, interval time.Duration) (net.Listener, net.Listener, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	pub, err := listenTCPWithRetry(ctx, public, interval)
	if err != nil {
		return nil, nil, fmt.Errorf("public listener: %w", err)
	}
	var priv net.Listener
	if socket != "" {
		priv, err = listenUDS(socket)
	} else {
		priv, err = listenTCPWithRetry(ctx, internal, interval)
	}
	if err != nil {
		_ = pub.Close()
		return nil, nil, fmt.Errorf("internal listener: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = pub.Close()
		_ = priv.Close()
		return nil, nil, err
	}
	return pub, priv, nil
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
			if waiting {
				log.Printf("listener %s wait ended: bound", address)
			}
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

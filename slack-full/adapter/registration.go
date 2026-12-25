package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	registrationWaitLimit     = 10 * time.Minute
	registrationRequestLimit  = 10 * time.Second
	registrationRetryInterval = 2500 * time.Millisecond
	registrationLogInterval   = time.Minute
)

// registrationError retains the response for both classification and the final
// startup error. Only explicit city lifecycle errors are safe to wait out.
type registrationError struct {
	status string
	code   int
	body   string
}

func (e *registrationError) Error() string {
	return fmt.Sprintf("register failed: %s — %s", e.status, e.body)
}

func retryableRegistrationError(err error) bool {
	// A bad hostname is a configuration failure, including a DNS timeout.
	// A certificate rejection also falls through as a permanent error.
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return false
	}
	var transport net.Error
	if errors.As(err, &transport) && transport.Timeout() {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var response *registrationError
	if !errors.As(err, &response) {
		return false
	}
	var problem struct {
		Code   string `json:"code"`
		Type   string `json:"type"`
		Detail string `json:"detail"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal([]byte(response.body), &problem)
	text := strings.TrimSpace(response.body)
	if problem.Detail != "" {
		text = strings.TrimSpace(problem.Detail)
	} else if problem.Error != "" {
		text = strings.TrimSpace(problem.Error)
	}
	switch response.code {
	case http.StatusServiceUnavailable:
		return problem.Code == "city_starting" || problem.Code == "city-starting" ||
			problem.Type == "urn:gascity:error:city-starting" ||
			strings.HasPrefix(text, "city_starting:")
	case http.StatusNotFound:
		return problem.Code == "city-not-found" || problem.Type == "urn:gascity:error:city-not-found" ||
			strings.HasPrefix(text, "not_found: city not found or not running:") ||
			text == "not_found: city not found or not running" ||
			text == "city-not-found" || strings.HasPrefix(text, "city-not-found:")
	}
	return false
}

// One deadline covers requests, body reads and sleeps. Signal cancellation is
// passed into the request too, so even a server that never replies cannot keep
// the process alive after SIGTERM. Timings are arguments for short offline tests.
func waitForRegistration(ctx context.Context, cfg config, limit, requestLimit, interval, logInterval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	started := time.Now()
	nextLog := started.Add(logInterval)
	waiting := false
	var last error
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("registration wait ended: %w (last response: %v)", err, last)
		}
		err := registerAdapterContext(ctx, cfg, requestLimit)
		if ctx.Err() != nil {
			return fmt.Errorf("registration wait ended: %w (last response: %v)", ctx.Err(), last)
		}
		if err == nil {
			log.Printf("registered with gc as provider=%s account=%s callback=%s/publish (waited %s)",
				cfg.provider, cfg.accountID, cfg.internalCallbackURL, time.Since(started).Round(time.Millisecond))
			return nil
		}
		last = err
		if !retryableRegistrationError(err) {
			return err
		}
		if !waiting {
			log.Printf("waiting for gc registration (limit %s, retry %s): %v", limit, interval, err)
			waiting = true
		} else if !time.Now().Before(nextLog) {
			log.Printf("still waiting for gc registration (%s elapsed): %v", time.Since(started).Round(time.Second), err)
			nextLog = time.Now().Add(logInterval)
		}
		if err := sleepCtx(ctx, interval); err != nil {
			return fmt.Errorf("registration wait ended: %w (last response: %v)", err, last)
		}
	}
}

// gc's proxy_process probe checks only the HTTP status, ignores the body, and
// kills processes that do not pass within five seconds. /healthz must therefore
// remain 200 during registration. /readyz is the stronger operator/smoke probe.
type startupReadiness struct {
	socketMode  bool
	registered  atomic.Bool
	publicBound atomic.Bool
}

func (s *startupReadiness) health(w http.ResponseWriter, r *http.Request) {
	handleHealthz(w, r)
	s.detail(w)
}

func (s *startupReadiness) detail(w io.Writer) {
	registered := "waiting"
	if s.registered.Load() {
		registered = "yes"
	}
	public := "waiting"
	if s.publicBound.Load() {
		public = "bound"
	}
	_, _ = fmt.Fprintf(w, "registered=%s\npublic_listener=%s\n", registered, public)
	if s.socketMode {
		socket := "connecting"
		if socketModeLive.Load() > 0 {
			socket = "connected"
		}
		_, _ = fmt.Fprintf(w, "socket=%s\n", socket)
	}
}

func (s *startupReadiness) ready(w http.ResponseWriter, r *http.Request) {
	if !s.registered.Load() || !s.publicBound.Load() {
		http.Error(w, "Slack adapter waiting for gc registration or public listener", http.StatusServiceUnavailable)
		s.detail(w)
		return
	}
	s.health(w, r)
}

func (s *startupReadiness) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" && !s.registered.Load() {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "Slack adapter waiting for gc registration; request not accepted\n")
			return
		}
		next.ServeHTTP(w, r)
	})
}

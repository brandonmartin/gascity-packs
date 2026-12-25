package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestRegistrationRetryContract(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		failures int
	}{
		{"starting four times", 503, `{"detail":"city_starting: demo is still starting"}`, 4},
		{"city code", 404, `{"code":"city-not-found"}`, 1},
		{"city problem type", 404, `{"type":"urn:gascity:error:city-not-found"}`, 1},
		{"legacy city detail", 404, `{"detail":"not_found: city not found or not running: demo"}`, 1},
		{"plain starting", 503, "city_starting: demo is still starting", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v0/city/demo/extmsg/adapters" || r.Method != "POST" || r.Header.Get("X-GC-Request") == "" {
					t.Errorf("bad registration request: %s %s", r.Method, r.URL.Path)
				}
				if int(calls.Add(1)) <= tc.failures {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}
			}))
			defer gc.Close()
			cfg := config{gcAPIBase: gc.URL, cityName: "demo"}
			if err := waitForRegistration(context.Background(), cfg, time.Second, registrationRequestLimit, time.Millisecond, time.Minute); err != nil {
				t.Fatal(err)
			}
			if got := int(calls.Load()); got != tc.failures+1 {
				t.Fatalf("registration requests = %d, want %d", got, tc.failures+1)
			}
		})
	}
}

func TestRegistrationRejectsOtherErrorsImmediately(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{401, `{"detail":"unauthorized"}`}, {403, `{"detail":"forbidden"}`},
		{400, "city_starting: not actually a 503"}, {422, "invalid request"},
		{404, `{"type":"urn:gascity:error:adapter-not-found"}`},
		{404, `{"detail":"route not found; city-not-found is only mentioned"}`},
		{503, `{"detail":"database unavailable"}`}, {500, "city_starting: wrong status"},
	} {
		t.Run(fmt.Sprint(tc.status, tc.body), func(t *testing.T) {
			var calls atomic.Int32
			gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer gc.Close()
			err := waitForRegistration(context.Background(), config{gcAPIBase: gc.URL}, time.Second, registrationRequestLimit, time.Millisecond, time.Minute)
			if err == nil || !strings.Contains(err.Error(), tc.body) || calls.Load() != 1 {
				t.Fatalf("error=%v calls=%d, want one failed attempt with original response", err, calls.Load())
			}
		})
	}
	if retryableRegistrationError(errors.New("connection refused")) {
		t.Fatal("arbitrary error text must not classify a transport failure")
	}
	if !retryableRegistrationError(fmt.Errorf("dial: %w", syscall.ECONNREFUSED)) {
		t.Fatal("wrapped ECONNREFUSED must be retryable")
	}
	for _, err := range []error{
		&net.DNSError{Err: "no such host", IsNotFound: true},
		&net.DNSError{Err: "DNS timeout", IsTimeout: true},
		fmt.Errorf("tls: %w", x509.UnknownAuthorityError{}),
	} {
		if retryableRegistrationError(err) {
			t.Fatalf("configuration error classified as retryable: %v", err)
		}
	}
}

func TestRegistrationTransientTransportFailures(t *testing.T) {
	for _, failure := range []string{"timeout", "eof", "reset"} {
		t.Run(failure, func(t *testing.T) {
			var calls atomic.Int32
			failures := int32(2)
			if failure == "timeout" {
				failures = 1
			}
			gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				if n <= failures {
					if failure == "timeout" {
						// Longer than one request's limit, shorter than the total
						// registration budget. A subsequent request succeeds.
						time.Sleep(100 * time.Millisecond)
					} else {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						if failure == "reset" {
							_ = conn.(*net.TCPConn).SetLinger(0)
						}
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(200)
			}))
			defer gc.Close()
			err := waitForRegistration(context.Background(), config{gcAPIBase: gc.URL}, time.Second, 20*time.Millisecond, time.Millisecond, time.Minute)
			if err != nil || calls.Load() != failures+1 {
				t.Fatalf("%s: error=%v calls=%d", failure, err, calls.Load())
			}
		})
	}
}

func TestRegistrationDeadlineAndProgress(t *testing.T) {
	readLog, cleanup := captureLog(t)
	defer cleanup()
	var calls atomic.Int32
	gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
		_, _ = io.WriteString(w, "city_starting: last answer")
	}))
	defer gc.Close()
	start := time.Now()
	err := waitForRegistration(context.Background(), config{gcAPIBase: gc.URL}, 60*time.Millisecond, registrationRequestLimit, 5*time.Millisecond, 20*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "city_starting: last answer") {
		t.Fatalf("lost deadline or last response: %v", err)
	}
	if time.Since(start) > time.Second || calls.Load() < 2 {
		t.Fatalf("unbounded wait or no retry: elapsed=%s calls=%d", time.Since(start), calls.Load())
	}
	logs := readLog()
	if strings.Count(logs, "waiting for gc registration (limit") != 1 || !strings.Contains(logs, "still waiting for gc registration") {
		t.Fatalf("missing paced progress logs: %s", logs)
	}
}

func TestRegistrationCancellationInterruptsRequestAndSleep(t *testing.T) {
	for _, hung := range []bool{false, true} {
		t.Run(fmt.Sprint("hung=", hung), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hung {
					_, _ = io.Copy(io.Discard, r.Body)
					cancel()
					<-r.Context().Done()
					return
				}
				w.WriteHeader(503)
				_, _ = io.WriteString(w, "city_starting: starting")
			}))
			defer gc.Close()
			if !hung {
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			start := time.Now()
			err := waitForRegistration(ctx, config{gcAPIBase: gc.URL}, time.Minute, registrationRequestLimit, time.Minute, time.Minute)
			if !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
				t.Fatalf("cancellation: %v after %s", err, time.Since(start))
			}
		})
	}
}

func TestRegistrationWaitConfig(t *testing.T) {
	for _, value := range []string{"", "3s", "0", "-1s", "forever"} {
		env := baseSlackEnv()
		env["REGISTER_WAIT_TIMEOUT"] = value
		cfg, err := loadConfigFromEnv(stubEnv(env))
		if value == "" && (err != nil || cfg.registerWaitTimeout != 10*time.Minute) {
			t.Fatalf("default: %s %v", cfg.registerWaitTimeout, err)
		}
		if value == "3s" && (err != nil || cfg.registerWaitTimeout != 3*time.Second) {
			t.Fatalf("override: %s %v", cfg.registerWaitTimeout, err)
		}
		if value != "" && value != "3s" && err == nil {
			t.Fatalf("accepted invalid timeout %q", value)
		}
	}
}

func TestRegistrationReadinessAndPublishGate(t *testing.T) {
	state := &startupReadiness{socketMode: true}
	var published int
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", state.health)
	mux.HandleFunc("/readyz", state.ready)
	mux.HandleFunc("/publish", func(w http.ResponseWriter, _ *http.Request) { published++; w.WriteHeader(200) })
	handler := state.gate(mux)
	for _, stage := range []string{"waiting", "registered", "bound"} {
		state.registered.Store(stage != "waiting")
		state.publicBound.Store(stage == "bound")
		for _, path := range []string{"/healthz", "/readyz", "/publish"} {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("POST", path, nil))
			want := 200
			if path == "/readyz" && stage != "bound" || path == "/publish" && stage == "waiting" {
				want = 503
			}
			if w.Code != want {
				t.Fatalf("%s %s = %d, want %d", stage, path, w.Code, want)
			}
			if path == "/healthz" || path == "/readyz" {
				if !strings.Contains(w.Body.String(), "socket=connecting") {
					t.Fatalf("socket information missing: %s", w.Body.String())
				}
			}
		}
	}
	if published != 2 {
		t.Fatalf("publish handler ran %d times, want only after registration", published)
	}
}

// These are actual subprocesses with the production retry interval and signal
// handler. Every external endpoint is a local fake; no live Slack call is made.
func TestRegistrationProcessHealthAndSIGTERM(t *testing.T) {
	for _, hung := range []bool{false, true} {
		t.Run(fmt.Sprint("hung=", hung), func(t *testing.T) {
			gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hung {
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
					return
				}
				w.WriteHeader(503)
				_, _ = io.WriteString(w, "city_starting: waiting")
			}))
			t.Cleanup(gc.Close)
			start := time.Now()
			cmd, socket, done := startAdapter(t, unusedAddress(t), "REGISTER_ON_START=true", "GC_API_BASE_URL="+gc.URL)
			deadline := start.Add(time.Second)
			var health string
			for time.Now().Before(deadline) {
				health, _ = unixHealth(socket)
				if strings.Contains(health, "registered=waiting") {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !strings.Contains(health, "registered=waiting") || time.Since(start) > time.Second {
				t.Fatalf("no liveness within 1s: %q after %s", health, time.Since(start))
			}
			client := unixClient(socket)
			defer client.CloseIdleConnections()
			for _, path := range []string{"/readyz", "/publish", "/publish-file", "/react"} {
				resp, err := client.Post("http://local"+path, "application/json", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 503 || !strings.Contains(string(body), "waiting for gc registration") {
					t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
				}
			}
			start = time.Now()
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("SIGTERM did not interrupt registration within 1s")
			}
		})
	}
}

func unixClient(socket string) *http.Client {
	return &http.Client{Timeout: time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
}

func TestRegistrationProcessFatalAndTimeout(t *testing.T) {
	for _, status := range []int{401, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "city_starting: original response")
			}))
			defer gc.Close()
			_, socket, done := startAdapter(t, unusedAddress(t), "REGISTER_ON_START=true", "REGISTER_WAIT_TIMEOUT=80ms", "GC_API_BASE_URL="+gc.URL)
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("registration failure exited successfully")
				}
			case <-time.After(time.Second):
				t.Fatal("fatal registration did not exit")
			}
			b, err := os.ReadFile(filepath.Join(filepath.Dir(socket), "adapter.log"))
			if err != nil || !strings.Contains(string(b), "original response") {
				t.Fatalf("last answer missing: %s %v", b, err)
			}
		})
	}
}

func TestRegistrationProcessConnectionRefusedThenRecovery(t *testing.T) {
	address := unusedAddress(t)
	publicAddress := unusedAddress(t)
	cmd, socket, done := startAdapter(t, publicAddress, "REGISTER_ON_START=true", "GC_API_BASE_URL=http://"+address)
	awaitHealth(t, socket, "registered=waiting")
	// Ensure an actual refused connection was observed before opening fake gc.
	deadline := time.Now().Add(time.Second)
	for {
		b, err := os.ReadFile(filepath.Join(filepath.Dir(socket), "adapter.log"))
		if err == nil && strings.Contains(string(b), "connection refused") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("refusal not logged: %s %v", b, err)
		}
		time.Sleep(time.Millisecond)
	}
	gc := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/extmsg/adapters") {
			w.WriteHeader(200)
		} else {
			w.WriteHeader(404)
		}
	}))
	gc.Listener.Close()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	gc.Listener = listener
	gc.Start()
	defer gc.Close()
	awaitHealth(t, socket, "registered=yes")
	awaitHealth(t, socket, "public_listener=bound")
	client := unixClient(socket)
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://local/readyz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("ready after recovery: %d", resp.StatusCode)
	}
	publicClient := &http.Client{Timeout: time.Second}
	for _, path := range []string{"/readyz", "/healthz"} {
		resp, err := publicClient.Get("http://" + publicAddress + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := 200
		if path == "/readyz" {
			want = 404
		}
		if resp.StatusCode != want || strings.Contains(string(body), "registered=") || strings.Contains(string(body), "public_listener=") {
			t.Fatalf("public startup state leak at %s: %d %s", path, resp.StatusCode, body)
		}
	}
	publicClient.CloseIdleConnections()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("adapter did not stop")
	}
}

func TestRegistrationProcessDeliversQueuedSlackEventOnce(t *testing.T) {
	var registered atomic.Bool
	var attempts, inbound, slackCalls atomic.Int32
	registrationStarted := make(chan struct{}, 1)
	gc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/city/test/extmsg/adapters":
			if attempts.Add(1) == 1 {
				registrationStarted <- struct{}{}
				w.WriteHeader(503)
				_, _ = io.WriteString(w, "city_starting: starting")
				return
			}
			registered.Store(true)
		case "/v0/city/test/extmsg/inbound":
			if !registered.Load() {
				t.Error("event arrived before registration")
			}
			inbound.Add(1)
			w.WriteHeader(202)
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer gc.Close()
	payload := messagePayload(t, "Ev-queued", "C_LEGACY", "1700000000.000901", "queued during startup")
	frame := eventsAPIFrame(t, "env-queued", payload, 0)
	acked := make(chan struct{}, 1)
	stop := make(chan struct{})
	var slackURL string
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slackCalls.Add(1)
		if !registered.Load() {
			t.Error("Slack intake opened before registration")
		}
		if r.URL.Path == "/apps.connections.open" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"url":%q}`, "ws"+strings.TrimPrefix(slackURL, "http")+"/socket")
			return
		}
		if r.URL.Path != "/socket" {
			t.Errorf("unexpected Slack call %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		// The fake Slack owns this pending envelope throughout startup. Send
		// it twice after connection: the retry must be acked but not dispatched.
		for i := 0; i < 2; i++ {
			if err := conn.Write(ctx, websocket.MessageText, frame); err != nil {
				return
			}
			_, ack, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if !strings.Contains(string(ack), "env-queued") {
				t.Errorf("bad ack: %s", ack)
				return
			}
		}
		acked <- struct{}{}
		<-stop
	}))
	slackURL = slack.URL
	defer slack.Close()
	defer close(stop)
	address := unusedAddress(t)
	cmd, socket, done := startAdapter(t, address, "REGISTER_ON_START=true", "GC_API_BASE_URL="+gc.URL,
		"SLACK_APP_TOKEN=xapp-test", "TEST_SLACK_BASE_URL="+slack.URL)
	select {
	case <-registrationStarted:
	case <-time.After(time.Second):
		t.Fatal("registration did not start")
	}
	awaitHealth(t, socket, "registered=waiting")
	if slackCalls.Load() != 0 {
		t.Fatal("Slack connected during registration wait")
	}
	conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatal("public events listener opened during registration wait")
	}
	select {
	case <-acked:
	case <-time.After(4 * time.Second):
		t.Fatal("queued Slack envelope not acked after registration")
	}
	awaitHealth(t, socket, "public_listener=bound")
	// Shutdown synchronizes with the child; inbound has also completed before
	// checking its count. No active handler may mutate the assertion afterwards.
	deadline := time.Now().Add(time.Second)
	for inbound.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if inbound.Load() != 1 || attempts.Load() != 2 {
		t.Fatalf("inbound=%d registrations=%d", inbound.Load(), attempts.Load())
	}
}

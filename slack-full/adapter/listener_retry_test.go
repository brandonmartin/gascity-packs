package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func occupied(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func TestBindWaitThenServeAndHealth(t *testing.T) {
	busy := occupied(t)
	address := busy.Addr().String()
	publicReservation := occupied(t)
	publicAddress := publicReservation.Addr().String()
	publicReservation.Close()
	type result struct {
		pub, priv net.Listener
		err       error
	}
	ready := make(chan result, 1)
	go func() {
		pub, priv, err := bindAdapterListeners(context.Background(), publicAddress, address, "", time.Second, 5*time.Millisecond)
		ready <- result{pub, priv, err}
	}()
	select {
	case r := <-ready:
		t.Fatalf("started before port released: %+v", r)
	case <-time.After(40 * time.Millisecond):
	}
	client := &http.Client{Timeout: 30 * time.Millisecond}
	if resp, err := client.Get("http://" + publicAddress + "/healthz"); err == nil {
		resp.Body.Close()
		t.Fatalf("public health answered before internal bind: %d", resp.StatusCode)
	}
	busy.Close()
	r := <-ready
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.pub.Close()
	defer r.priv.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealthz)
	srv := &http.Server{Handler: mux}
	go srv.Serve(r.priv)
	defer srv.Close()
	resp, err := http.Get("http://" + r.priv.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status %d", resp.StatusCode)
	}
}

func TestBindTimeoutAndFatalExit(t *testing.T) {
	if addr := os.Getenv("TEST_BUSY_ADDRESS"); addr != "" {
		run(100 * time.Millisecond)
		os.Exit(0)
	}
	busy := occupied(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestBindTimeoutAndFatalExit$")
	dir := t.TempDir()
	cmd.Env = []string{
		"TEST_BUSY_ADDRESS=" + busy.Addr().String(), "LISTEN_PUBLIC=" + busy.Addr().String(),
		"LISTEN_INTERNAL=127.0.0.1:0", "REGISTER_ON_START=false", "GC_CITY_NAME=test",
		"GC_CITY_PATH=" + dir, "GC_API_BASE_URL=http://127.0.0.1:1", "SLACK_WORKSPACE_ID=TTEST",
		"SLACK_BOT_TOKEN=test-token", "IDENTITY_STORE_PATH=" + dir + "/identities.json",
		"HANDLE_ALIAS_STORE_PATH=" + dir + "/aliases.json", "INBOUND_FILE_STORE=" + dir + "/inbound",
	}
	start := time.Now()
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() == 0 || !strings.Contains(string(out), "still in use after wait") {
		t.Fatalf("exit=%v output=%s", err, out)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout took too long")
	}
}

func TestBindOtherErrorAndCancellation(t *testing.T) {
	start := time.Now()
	_, _, err := bindAdapterListeners(context.Background(), "127.0.0.1:notaport", "127.0.0.1:0", "", time.Second, 5*time.Millisecond)
	if err == nil || errors.Is(err, syscall.EADDRINUSE) || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("non-busy error was not immediate: %v", err)
	}
	busy := occupied(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := bindAdapterListeners(ctx, busy.Addr().String(), "127.0.0.1:0", "", time.Second, 5*time.Millisecond)
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	start = time.Now()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("cancel: %v", err)
	}
}

func TestShutdownReleasesPublicListener(t *testing.T) {
	l := occupied(t)
	address := l.Addr().String()
	srv := &http.Server{Handler: http.NewServeMux()}
	go srv.Serve(l)
	resp, err := http.Get("http://" + address + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	replacement, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatalf("port still held after shutdown: %v", err)
	}
	replacement.Close()
}

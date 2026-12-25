package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAdapterProcessHelper(t *testing.T) {
	if os.Getenv("TEST_ADAPTER_CHILD") != "1" {
		return
	}
	if base := os.Getenv("TEST_SLACK_BASE_URL"); base != "" {
		slackAPIBase = base
	}
	run(1200 * time.Millisecond)
	os.Exit(0)
}

func startAdapter(t *testing.T, addr string, overrides ...string) (*exec.Cmd, string, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	socket := filepath.Join(dir, "adapter.sock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestAdapterProcessHelper$")
	cmd.Env = []string{
		"TEST_ADAPTER_CHILD=1", "GORACE=atexit_sleep_ms=0", "LISTEN_PUBLIC=" + addr, "GC_SERVICE_SOCKET=" + socket,
		"REGISTER_ON_START=false", "GC_SERVICE_URL_PREFIX=/v0/city/test/svc/slack", "GC_CITY_NAME=test", "GC_CITY_PATH=" + dir,
		"GC_API_BASE_URL=http://127.0.0.1:1", "SLACK_WORKSPACE_ID=TTEST", "SLACK_BOT_TOKEN=test-token",
		"IDENTITY_STORE_PATH=" + filepath.Join(dir, "identities.json"), "HANDLE_ALIAS_STORE_PATH=" + filepath.Join(dir, "aliases.json"),
		"INBOUND_FILE_STORE=" + filepath.Join(dir, "inbound"),
	}
	for _, override := range overrides {
		key, _, _ := strings.Cut(override, "=")
		for i := 0; i < len(cmd.Env); i++ {
			if strings.HasPrefix(cmd.Env[i], key+"=") {
				cmd.Env = append(cmd.Env[:i], cmd.Env[i+1:]...)
				break
			}
		}
		cmd.Env = append(cmd.Env, override)
	}
	logFile, err := os.Create(filepath.Join(dir, "adapter.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() { done <- cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		select {
		case <-exited:
		default:
			cmd.Process.Kill()
			<-exited
		}
	})
	return cmd, socket, done
}

func unixHealth(socket string) (string, error) {
	client := &http.Client{Timeout: 100 * time.Millisecond, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://local/healthz")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("health status %d", resp.StatusCode)
	}
	return string(b), err
}

func awaitHealth(t *testing.T, socket, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if body, err := unixHealth(socket); err == nil && strings.Contains(body, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	body, err := unixHealth(socket)
	logBytes, _ := os.ReadFile(filepath.Join(filepath.Dir(socket), "adapter.log"))
	t.Fatalf("health missing %q: %q %v; log: %s", want, body, err, logBytes)
}

func unusedAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := l.Addr().String()
	l.Close()
	return a
}

func TestAdapterReloadOverlap(t *testing.T) {
	address := unusedAddress(t)
	old, oldSocket, oldDone := startAdapter(t, address)
	awaitHealth(t, oldSocket, "public_listener=bound")
	_, newSocket, newDone := startAdapter(t, address)
	awaitHealth(t, newSocket, "public_listener=waiting")
	if err := old.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := <-oldDone; err != nil {
		t.Fatalf("old stop: %v", err)
	}
	awaitHealth(t, newSocket, "public_listener=bound")
	resp, err := http.Post("http://"+address+"/slack/events", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Slack events status %d", resp.StatusCode)
	}
	select {
	case err := <-newDone:
		t.Fatalf("new process exited: %v", err)
	default:
	}
}

func TestAdapterPublicWaitTimeout(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cmd, socket, done := startAdapter(t, busy.Addr().String())
	awaitHealth(t, socket, "public_listener=waiting")
	select {
	case err := <-done:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() == 0 {
			t.Fatalf("expected nonzero exit: %v", err)
		}
		b, e := os.ReadFile(filepath.Join(filepath.Dir(socket), "adapter.log"))
		if e != nil || !strings.Contains(string(b), "still in use after wait") {
			t.Fatalf("missing error: %s %v", b, e)
		}
	case <-time.After(3 * time.Second):
		cmd.Process.Kill()
		t.Fatal("wait did not expire")
	}
}

func TestAdapterOtherBindErrorAndStop(t *testing.T) {
	cmd, socket, done := startAdapter(t, "127.0.0.1:notaport")
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("bad address succeeded")
		}
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("bad address did not fail promptly")
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cmd, socket, done = startAdapter(t, busy.Addr().String())
	awaitHealth(t, socket, "public_listener=waiting")
	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("stop did not interrupt wait")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("stop took too long")
	}
}

func TestInternalTCPRetry(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := busy.Addr().String()
	done := make(chan error, 1)
	go func() {
		l, e := bindInternalListener(context.Background(), addr, "", time.Second, 5*time.Millisecond)
		if e == nil {
			l.Close()
		}
		done <- e
	}()
	time.Sleep(30 * time.Millisecond)
	busy.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

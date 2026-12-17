package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const journalBody = `{"session_id":"s1","conversation":{"conversation_id":"C1"},"text":"hello","idempotency_key":"same-key"}`

func journalPublish(t *testing.T, dir, body string) (int, publishReceipt) {
	t.Helper()
	w := httptest.NewRecorder()
	handlePublish(config{slackBotToken: "test", publishReceiptDir: dir}, nil, nil, newPublishDedupCache(publishDedupTTL))(w, httptest.NewRequest("POST", "/publish", strings.NewReader(body)))
	var receipt publishReceipt
	_ = json.Unmarshal(w.Body.Bytes(), &receipt)
	return w.Code, receipt
}
func TestJournalProcess(t *testing.T) {
	if os.Getenv("SLACK_JOURNAL_CHILD") == "" {
		return
	}
	slackAPIBase = os.Getenv("SLACK_FAKE_URL")
	_, receipt := journalPublish(t, os.Getenv("SLACK_JOURNAL_DIR"), journalBody)
	if receipt.MessageID != "1700.001" || !receipt.Delivered || receipt.Metadata["delivery_status"] != "accepted_unconfirmed" {
		t.Fatalf("receipt: %+v", receipt)
	}
}
func TestJournalAcrossProcessesAndRestart(t *testing.T) {
	var posts atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat.postMessage" {
			posts.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"ts":"1700.001"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"messages":[]}`))
	}))
	defer fake.Close()
	dir := t.TempDir()
	child := func() *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=^TestJournalProcess$")
		c.Env = append(os.Environ(), "SLACK_JOURNAL_CHILD=1", "SLACK_FAKE_URL="+fake.URL, "SLACK_JOURNAL_DIR="+dir)
		return c
	}
	// Separate address spaces overlap; the third invocation is a fresh restart.
	a, b := child(), child()
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	if out, err := b.CombinedOutput(); err != nil {
		t.Fatalf("second: %s %v", out, err)
	}
	if err := a.Wait(); err != nil {
		t.Fatal(err)
	}
	if out, err := child().CombinedOutput(); err != nil {
		t.Fatalf("restart: %s %v", out, err)
	}
	if posts.Load() != 1 {
		t.Fatalf("posts=%d", posts.Load())
	}
	data, err := os.ReadFile(filepath.Join(dir, "receipts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hello") || strings.Contains(string(data), "same-key") {
		t.Fatal("journal leaked payload/key")
	}
	original := slackAPIBase
	slackAPIBase = fake.URL
	defer func() { slackAPIBase = original }()
	if code, _ := journalPublish(t, dir, strings.Replace(journalBody, "hello", "different", 1)); code != 409 {
		t.Fatalf("conflict status=%d", code)
	}
	var entries map[string]journalEntry
	_ = json.Unmarshal(data, &entries)
	for k, e := range entries {
		e.Expires = time.Now().Add(-time.Second)
		entries[k] = e
	}
	if err := savePublishJournal(filepath.Join(dir, "receipts.json"), entries); err != nil {
		t.Fatal(err)
	}
	journalPublish(t, dir, journalBody)
	if posts.Load() != 2 {
		t.Fatalf("expired receipt did not free key: %d", posts.Load())
	}
	if err := os.WriteFile(filepath.Join(dir, "receipts.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _ := journalPublish(t, dir, journalBody); code != 503 {
		t.Fatalf("corrupt journal status=%d", code)
	}
	if posts.Load() != 2 {
		t.Fatal("corrupt journal reposted")
	}
}
func TestPublishRefusesNonRootBeforePosting(t *testing.T) {
	var posts atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat.postMessage" {
			posts.Add(1)
		}
		_, _ = w.Write([]byte(`{"ok":true,"messages":[{"ts":"1700.002","thread_ts":"1700.001"}]}`))
	}))
	defer fake.Close()
	original := slackAPIBase
	slackAPIBase = fake.URL
	defer func() { slackAPIBase = original }()
	body := strings.Replace(journalBody, `"text":"hello"`, `"reply_to_message_id":"1700.002","text":"hello"`, 1)
	_, receipt := journalPublish(t, t.TempDir(), body)
	if receipt.Delivered || receipt.MessageID != "" || posts.Load() != 0 {
		t.Fatalf("nonroot posted: %+v posts=%d", receipt, posts.Load())
	}
}

func TestJournalInterruptedWriterNeverReposts(t *testing.T) {
	for _, phase := range []string{"post", "readback"} {
		t.Run(phase, func(t *testing.T) {
			reached := make(chan struct{}, 1)
			release := make(chan struct{})
			var posts atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/chat.postMessage" {
					posts.Add(1)
					if phase == "post" {
						reached <- struct{}{}
						<-release
					}
					_, _ = w.Write([]byte(`{"ok":true,"ts":"1700.001"}`))
					return
				}
				if phase == "readback" {
					reached <- struct{}{}
					<-release
				}
				_, _ = w.Write([]byte(`{"ok":true,"messages":[]}`))
			}))
			defer fake.Close()
			defer close(release)
			dir := t.TempDir()
			child := exec.Command(os.Args[0], "-test.run=^TestJournalProcess$")
			child.Env = append(os.Environ(), "SLACK_JOURNAL_CHILD=1", "SLACK_FAKE_URL="+fake.URL, "SLACK_JOURNAL_DIR="+dir)
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer child.Process.Kill()
			select {
			case <-reached:
			case <-time.After(10 * time.Second):
				t.Fatal("child did not reach Slack")
			}
			_ = child.Process.Kill()
			_ = child.Wait()
			original := slackAPIBase
			slackAPIBase = fake.URL
			defer func() { slackAPIBase = original }()
			_, receipt := journalPublish(t, dir, journalBody)
			if posts.Load() != 1 {
				t.Fatalf("interrupted post duplicated: %d", posts.Load())
			}
			if phase == "post" && receipt.Metadata["delivery_status"] != "unknown" {
				t.Fatalf("lost intent: %+v", receipt)
			}
			if phase == "readback" && receipt.MessageID != "1700.001" {
				t.Fatalf("lost accepted ts: %+v", receipt)
			}
		})
	}
}

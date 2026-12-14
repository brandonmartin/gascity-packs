package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const fileVisible = `{"ok":true,"messages":[{"ts":"171.002","files":[{"id":"F123"}]}]}`

func uploadFixture(t *testing.T) (*fakeSlackFiles, http.HandlerFunc, publishFileRequest) {
	t.Helper()
	fastReadbackTimings(t)
	fake := newFakeSlackFiles(t)
	original := slackAPIBase
	slackAPIBase = fake.server.URL
	t.Cleanup(func() { slackAPIBase = original })
	dir := tempDirResolved(t)
	path := filepath.Join(dir, "private-file.txt")
	if err := os.WriteFile(path, []byte("private bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	handler := handlePublishFile(config{fileUploadRoot: dir, slackBotToken: "xoxb-test"}, nil)
	req := publishFileRequest{Conversation: conversationRef{ConversationID: "C1", Kind: "room"}, FilePath: path, InitialComment: "private comment", IdempotencyKey: "dr-3msk6.3-test-vector"}
	return fake, handler, req
}

func postFile(t *testing.T, handler http.HandlerFunc, req publishFileRequest) publishFileReceipt {
	t.Helper()
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest("POST", "/publish-file", strings.NewReader(string(body))))
	var receipt publishFileReceipt
	if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || w.Code != 200 {
		t.Errorf("upload: %d %s", w.Code, w.Body.String())
	}
	return receipt
}

func TestUploadBudget(t *testing.T) {
	if uploadBudget(0) != 28*time.Second || uploadBudget(58) != 58*time.Second ||
		uploadBudget(900) != 58*time.Second || uploadCompletionReserve != time.Second ||
		lookupTimeout != 750*time.Millisecond {
		t.Fatal("unexpected upload timeouts")
	}
	if uploadTimeout+time.Second >= 30*time.Second || maxUploadTimeout >= 60*time.Second {
		t.Fatal("no headroom for the receipt and private lookup")
	}
}

// Virtual time lets the HTTP stubs spend real production budgets without
// sleeping on the wall clock. A slow readback gets only the unused time.
func TestUploadSlowTransfer(t *testing.T) {
	for _, tc := range []struct {
		name             string
		seconds          int
		transfer, budget time.Duration
		expires          bool
	}{
		{"gc", 0, 20 * time.Second, 28 * time.Second, false},
		{"direct", 58, 50 * time.Second, 58 * time.Second, false},
		{"before completion", 0, 27*time.Second + time.Millisecond, 28 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := tempDirResolved(t)
			path := filepath.Join(dir, "video.mp4")
			if err := os.WriteFile(path, []byte("video"), 0600); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				var starts, completions, reads int
				transfer := tc.transfer
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var body string
					switch r.URL.Path {
					case "/api/files.getUploadURLExternal":
						starts++
						body = `{"ok":true,"file_id":"F1","upload_url":"https://stub.invalid/bytes"}`
					case "/bytes":
						time.Sleep(transfer)
						body = "OK"
					case "/api/files.completeUploadExternal":
						completions++
						body = `{"ok":true}`
					case "/api/conversations.history":
						reads++
						<-r.Context().Done()
						return nil, r.Context().Err()
					default:
						t.Fatalf("unexpected request %s", r.URL)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})
				writeClient, readClient := http.DefaultClient, slackReadbackHTTPClient
				http.DefaultClient = &http.Client{Transport: transport}
				slackReadbackHTTPClient = &http.Client{Transport: transport, Timeout: slackReadbackTimings.clientTimeout}
				defer func() { http.DefaultClient, slackReadbackHTTPClient = writeClient, readClient }()
				h := handlePublishFile(config{fileUploadRoot: dir, slackBotToken: "test"}, nil)
				req := publishFileRequest{Conversation: conversationRef{ConversationID: "C1"}, FilePath: path, IdempotencyKey: "slow", TimeoutSeconds: tc.seconds}
				start := time.Now()
				got := postFile(t, h, req)
				if tc.expires {
					if got.Delivered || got.FileID != "" || got.FailureKind != "transient" || completions != 0 || reads != 0 {
						t.Fatalf("expired transfer continued: %+v, completions %d, reads %d", got, completions, reads)
					}
					transfer = time.Second
					got = postFile(t, h, req)
					if starts != 2 || completions != 1 || !got.Delivered {
						t.Fatalf("key was not released: %+v", got)
					}
					return
				}
				if !got.Delivered || got.Status != uploadUnconfirmed || got.FileID != "F1" || got.FailureKind != "" || completions != 1 || reads == 0 || time.Since(start) != tc.budget {
					t.Fatalf("receipt %+v after %s, completions %d, reads %d", got, time.Since(start), completions, reads)
				}
				req.TimeoutSeconds = 30
				if again := postFile(t, h, req); again != got || starts != 1 {
					t.Fatalf("changed timeout invalidated key: %+v, starts %d", again, starts)
				}
			})
		})
	}
}

func TestUploadFindsThreadShareAndReplays(t *testing.T) {
	fake, h, req := uploadFixture(t)
	req.ReplyToMessageID = "171.001"
	var reads atomic.Int32
	fake.readback = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer xoxb-test" || r.URL.Path != "/conversations.replies" || q.Get("ts") != "171.001" || q.Get("channel") != "C1" || q.Get("oldest") == "" {
			t.Errorf("bad read %s %s", r.Method, r.URL)
		}
		if reads.Add(1) == 1 {
			io.WriteString(w, `{"ok":true,"messages":[{"ts":"171.001","files":[{"id":"F123"}]},{"ts":"171.007","thread_ts":"171.003","files":[{"id":"F123"}]},{"ts":"171.008","text":"private comment","files":[{"id":"F999"}]}]}`)
			return
		}
		io.WriteString(w, `{"ok":true,"messages":[{"ts":"171.002","thread_ts":"171.001","files":[{"id":"F123"}]}]}`)
	}
	got := postFile(t, h, req)
	if !got.Delivered || got.Status != "confirmed" || got.FileID != "F123" || got.MessageID != "171.002" || got.FailureKind != "" {
		t.Fatalf("receipt: %+v", got)
	}
	if c := fake.completeBody; c.ThreadTS != req.ReplyToMessageID || c.ChannelID != "C1" || c.InitialComment != "private comment\n\n_ref:50e90a583c36_" {
		t.Fatalf("completion: %+v", c)
	}
	if again := postFile(t, h, req); again != got || reads.Load() != 2 || fake.starts.Load() != 1 || fake.completions.Load() != 1 {
		t.Fatalf("replay: %+v, reads %d", again, reads.Load())
	}

	for query, want := range map[string]int{
		"file_id=F123&conversation_id=C1&thread_ts=171.001": 200,
		"file_id=F123&conversation_id=C1":                   404,
		"file_id=F123&conversation_id=C2&thread_ts=171.001": 404,
		"file_id=F999&conversation_id=C1&thread_ts=171.001": 404,
	} {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest("GET", "/publish-file?"+query, nil))
		if w.Code != want {
			t.Fatalf("lookup %s: %d", query, w.Code)
		}
		if want != 200 {
			continue
		}
		var evidence map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &evidence); err != nil || len(evidence) != 6 || evidence["file_id"] != "F123" || evidence["conversation_id"] != "C1" || evidence["message_id"] != "171.002" || evidence["thread_ts"] != "171.001" || evidence["status"] != "confirmed" || evidence["reference_marker"] != got.Marker {
			t.Fatalf("private projection: %s", w.Body.String())
		}
	}
}

func TestUploadPendingCompletionNeverReposts(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		accepted   bool
	}{
		{"accepted", `{"ok":true}`, true},
		{"disconnected", "", false},
		{"empty response", "", false},
		{"missing decision", `{}`, false},
		{"broken response", `{"ok":`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, h, req := uploadFixture(t)
			fake.completeResp = tc.body
			if tc.name == "disconnected" {
				fake.onComplete = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
			}
			req.InitialComment = ""
			var reads atomic.Int32
			fake.readback = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/conversations.history" || r.URL.Query().Get("channel") != "C1" || r.URL.Query().Has("ts") {
					t.Errorf("bad read %s", r.URL)
				}
				if int(reads.Add(1)) <= 2*slackReadbackTimings.attempts {
					io.WriteString(w, `{"ok":true,"messages":[]}`)
					return
				}
				io.WriteString(w, fileVisible)
			}
			got := postFile(t, h, req)
			if got.Delivered != tc.accepted || got.MessageID != "" || got.FileID != "F123" || reads.Load() != 3 || fake.completeBody.InitialComment != "_ref:50e90a583c36_" {
				t.Fatalf("receipt: %+v, reads %d", got, reads.Load())
			}
			if tc.accepted && (got.Status != "accepted, not confirmed" || got.FailureKind != "" || got.Error != "") {
				t.Errorf("accepted upload looks failed: %+v", got)
			}
			if !tc.accepted && (got.Status != "completion unknown" || got.FailureKind != "permanent") {
				t.Errorf("ambiguous upload: %+v", got)
			}
			if again := postFile(t, h, req); again != got {
				t.Errorf("still pending: %+v", again)
			}
			confirmed := postFile(t, h, req)
			if !confirmed.Delivered || confirmed.MessageID != "171.002" || confirmed.FailureKind != "" || confirmed.Error != "" || fake.starts.Load() != 1 || fake.completions.Load() != 1 {
				t.Errorf("late confirmation: %+v, starts %d", confirmed, fake.starts.Load())
			}
		})
	}
}

func TestUploadKeyConflict(t *testing.T) {
	fake, h, req := uploadFixture(t)
	if got := postFile(t, h, req); !got.Delivered || got.Status != uploadUnconfirmed {
		t.Fatalf("missing scope: %+v", got)
	}
	other := filepath.Join(filepath.Dir(req.FilePath), "other.txt")
	if err := os.WriteFile(other, []byte("private bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"channel", "thread", "path", "contents"} {
		changed := req
		switch change {
		case "channel":
			changed.Conversation.ConversationID = "C2"
		case "thread":
			changed.ReplyToMessageID = "171.001"
		case "path":
			changed.FilePath = other
		case "contents":
			if err := os.WriteFile(req.FilePath, []byte("changed bytes"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if got := postFile(t, h, changed); got.Delivered || got.FailureKind != "permanent" || !strings.Contains(got.Error, "idempotency key") || fake.starts.Load() != 1 {
			t.Errorf("%s conflict: %+v", change, got)
		}
	}
}

func TestUploadConcurrentRetry(t *testing.T) {
	fake, h, req := uploadFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	fake.onComplete = func(w http.ResponseWriter, r *http.Request) {
		if fake.completions.Load() == 1 {
			close(started)
			<-release
		}
		io.WriteString(w, `{"ok":true}`)
	}
	fake.readback = func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, fileVisible) }
	result := make(chan publishFileReceipt, 2)
	go func() { result <- postFile(t, h, req) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("did not reach completion")
	}
	go func() { result <- postFile(t, h, req) }()
	different := req
	different.Conversation.ConversationID = "C2"
	conflict := postFile(t, h, different)
	close(release)
	first, second := <-result, <-result
	if conflict.FailureKind != "permanent" || !first.Delivered || first != second || fake.starts.Load() != 1 || fake.completions.Load() != 1 {
		t.Fatalf("got %+v and %+v, conflict %+v, starts %d", first, second, conflict, fake.starts.Load())
	}
}

func TestUploadExplicitRefusalAndEarlyFailureAllowRetry(t *testing.T) {
	for _, step := range []string{"getURL", "upload", "complete"} {
		t.Run(step, func(t *testing.T) {
			fake, h, req := uploadFixture(t)
			original := fake.getURLResp
			switch step {
			case "getURL":
				fake.getURLResp = `{"ok":false,"error":"missing_scope"}`
			case "upload":
				fake.uploadStatus = 500
			case "complete":
				fake.completeResp = `{"ok":false,"error":"channel_not_found"}`
			}
			if got := postFile(t, h, req); got.Delivered || got.FailureKind == "" {
				t.Fatalf("unexpected success: %+v", got)
			}
			fake.getURLResp, fake.uploadStatus, fake.completeResp = original, 200, `{"ok":true}`
			if got := postFile(t, h, req); !got.Delivered || fake.starts.Load() != 2 {
				t.Fatalf("retry: %+v", got)
			}
		})
	}
}

func TestUploadMarkerAndUnkeyedBehavior(t *testing.T) {
	fake, h, req := uploadFixture(t)
	req.InitialComment = strings.Repeat("a", slackMaxMessageLength-referenceMarkerOverhead)
	if got := postFile(t, h, req); got.Marker != referenceMarker(req.IdempotencyKey) || len(fake.completeBody.InitialComment) != slackMaxMessageLength {
		t.Fatalf("marker should fit: %+v", got)
	}
	req.InitialComment += "b"
	req.IdempotencyKey = "over"
	if got := postFile(t, h, req); !got.Delivered || got.Marker != "skipped_too_long" || fake.completeBody.InitialComment != req.InitialComment {
		t.Fatalf("marker did not fit: %+v", got)
	}
	req.IdempotencyKey = ""
	req.InitialComment = "original"
	for range 2 {
		if got := postFile(t, h, req); got.Marker != "" || fake.completeBody.InitialComment != "original" {
			t.Fatalf("unkeyed: %+v", got)
		}
	}
	if fake.starts.Load() != 4 {
		t.Fatal("unkeyed upload was deduplicated")
	}
}

func TestUploadExpiry(t *testing.T) {
	fake, _, req := uploadFixture(t)
	req.Filename = filepath.Base(req.FilePath)
	cache := newUploadCache()
	now := time.Now()
	cache.now = func() time.Time { return now }
	publish := func() {
		if got := cache.publish(context.Background(), "token", req, []byte("file")); !got.Delivered {
			t.Fatalf("upload failed: %+v", got)
		}
	}
	publish()
	now = now.Add(publishDedupTTL - time.Second)
	publish()
	if fake.starts.Load() != 1 {
		t.Fatal("early expiry")
	}
	now = now.Add(time.Second)
	w := httptest.NewRecorder()
	cache.lookup(w, httptest.NewRequest("GET", "/publish-file?conversation_id=C1&file_id=F123", nil), "token")
	if w.Code != 404 {
		t.Fatal("stale lookup")
	}
	publish()
	if fake.starts.Load() != 2 {
		t.Fatal("retry extended expiry")
	}
}

func TestUploadGCReplayLookupCanConfirmLateShare(t *testing.T) {
	fake, _, req := uploadFixture(t)
	req.Filename = filepath.Base(req.FilePath)
	cache := newUploadCache()
	now := time.Now()
	cache.now = func() time.Time { return now }
	var visible atomic.Bool
	fake.readback = func(w http.ResponseWriter, r *http.Request) {
		if visible.Load() {
			io.WriteString(w, fileVisible)
		} else {
			io.WriteString(w, `{"ok":true,"messages":[]}`)
		}
	}
	lookup := func() fileShare {
		w := httptest.NewRecorder()
		cache.lookup(w, httptest.NewRequest("GET", "/publish-file?conversation_id=C1&file_id=F123", nil), "token")
		var share fileShare
		if err := json.Unmarshal(w.Body.Bytes(), &share); err != nil {
			t.Fatal(err)
		}
		return share
	}
	publish := func() publishFileReceipt { return cache.publish(context.Background(), "token", req, []byte("file")) }
	if got := publish(); !got.Delivered || got.MessageID != "" {
		t.Fatalf("expected pending share: %+v", got)
	}
	visible.Store(true)
	if share := lookup(); share.Status != uploadUnconfirmed || share.MessageID != "" {
		t.Fatalf("initial lookup: %+v", share)
	}
	now = now.Add(2 * time.Second)
	if share := lookup(); share.Status != "confirmed" || share.MessageID != "171.002" {
		t.Fatalf("retry lookup: %+v", share)
	}
	visible.Store(false)
	if got := publish(); got.MessageID != "171.002" || fake.starts.Load() != 1 {
		t.Fatalf("retry lost confirmation: %+v", got)
	}
}

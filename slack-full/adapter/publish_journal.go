package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type publishSaveKey struct{}
type journalEntry struct {
	Fingerprint string         `json:"fingerprint"`
	Receipt     publishReceipt `json:"receipt"`
	Expires     time.Time      `json:"expires"`
}

// The stable lock spans POST and readback across processes. An intent is
// fsynced before POST, and the accepted timestamp before readback. A killed
// writer leaves an unknown outcome that blocks reposting for the TTL.
// Only hashes and receipts are stored; storage errors fail closed.
func handlePublish(cfg config, reg *identityRegistry, aliases *userAliasMap, cache *publishDedupCache) http.HandlerFunc {
	inner := handlePublishMemory(cfg, reg, aliases, cache)
	return func(w http.ResponseWriter, r *http.Request) {
		if cfg.publishReceiptDir == "" || r.Method != http.MethodPost {
			inner(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil || len(body) > 1<<20 {
			http.Error(w, "invalid publish body", 400)
			return
		}
		var req publishRequest
		if json.Unmarshal(body, &req) != nil {
			http.Error(w, "invalid publish JSON", 400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if req.IdempotencyKey == "" || (req.SessionID == "" && req.Metadata[metadataKeySourceSessionID] == "") {
			inner(w, r)
			return
		}
		if err = os.MkdirAll(cfg.publishReceiptDir, 0700); err != nil {
			http.Error(w, "publish journal unavailable", 503)
			return
		}
		lock, err := os.OpenFile(filepath.Join(cfg.publishReceiptDir, "journal.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			http.Error(w, "publish journal unavailable", 503)
			return
		}
		defer lock.Close()
		for {
			err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			if err == nil {
				break
			}
			if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
				http.Error(w, "publish lock unavailable", 503)
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		path := filepath.Join(cfg.publishReceiptDir, "receipts.json")
		entries := map[string]journalEntry{}
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, &entries)
		}
		if err != nil && !os.IsNotExist(err) {
			http.Error(w, "publish journal unreadable", 503)
			return
		}
		for key, e := range entries {
			if !time.Now().Before(e.Expires) {
				delete(entries, key)
			}
		}
		digest := sha256.Sum256([]byte(req.IdempotencyKey))
		key := hex.EncodeToString(digest[:])
		// Bind the key to destination, body and attribution. Conflicts cannot post.
		req.IdempotencyKey = ""
		normalized, _ := json.Marshal(req)
		sum := sha256.Sum256(normalized)
		fingerprint := hex.EncodeToString(sum[:])
		if e, ok := entries[key]; ok {
			if e.Fingerprint != fingerprint {
				http.Error(w, "idempotency key payload conflict", 409)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(e.Receipt)
			return
		}
		save := func(receipt publishReceipt) error {
			entries[key] = journalEntry{Fingerprint: fingerprint, Receipt: receipt, Expires: time.Now().Add(publishDedupTTL)}
			return savePublishJournal(path, entries)
		}
		pending := publishReceipt{Conversation: req.Conversation, Metadata: map[string]string{"delivery_status": "unknown", "retry": "do_not_repost"}}
		if err = save(pending); err != nil {
			http.Error(w, "publish intent persistence failed", 503)
			return
		}
		// Durable mode uses only the journal; an old memory entry must not outlive it.
		capture := &publishCapture{header: make(http.Header)}
		handlePublishMemory(cfg, reg, aliases, newPublishDedupCache(publishDedupTTL))(capture, r.WithContext(context.WithValue(r.Context(), publishSaveKey{}, save)))
		var receipt publishReceipt
		if json.Unmarshal(capture.body.Bytes(), &receipt) == nil {
			if publishReceiptBlocksRepost(receipt) {
				err = save(receipt)
			} else if receipt.FailureKind != "transient" {
				// Definite Slack rejection or validation failure frees the key. A transport
				// failure may have landed, so its intent remains until expiration.
				delete(entries, key)
				err = savePublishJournal(path, entries)
			}
		}
		if err != nil {
			http.Error(w, "publish receipt persistence failed; do not repost", 503)
			return
		}
		for k, v := range capture.header {
			w.Header()[k] = v
		}
		if capture.status != 0 {
			w.WriteHeader(capture.status)
		}
		_, _ = w.Write(capture.body.Bytes())
	}
}

type publishCapture struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (c *publishCapture) Header() http.Header         { return c.header }
func (c *publishCapture) WriteHeader(code int)        { c.status = code }
func (c *publishCapture) Write(b []byte) (int, error) { return c.body.Write(b) }

func savePublishJournal(path string, entries map[string]journalEntry) error {
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".receipts-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Refuse a reply timestamp or unreadable target before POST. Slack history
// returns roots; a reply, even if exposed there, has a different thread_ts.
func validatePublishThread(token, channel, ts string) error {
	req, err := newSlackReadbackRequest(token, channel, ts, "")
	if err != nil {
		return err
	}
	return readSlackMessages(slackReadbackHTTPClient, req, func(messages []slackReadbackMessage) error {
		for _, m := range messages {
			if m.TS == ts && (m.ThreadTS == "" || m.ThreadTS == ts) {
				return nil
			}
		}
		return fmt.Errorf("reply target must be a readable thread root")
	})
}

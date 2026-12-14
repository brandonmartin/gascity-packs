package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// gc waits 30s. The direct CLI waits 60s. Leave room to return the
// receipt even when the upload or readback exhausts the adapter budget.
const (
	uploadTimeout           = 28 * time.Second
	maxUploadTimeout        = 58 * time.Second
	uploadCompletionReserve = time.Second
	lookupTimeout           = 750 * time.Millisecond
	uploadUnconfirmed       = "accepted, not confirmed"
)

func uploadBudget(seconds int) time.Duration {
	if seconds <= 0 {
		return uploadTimeout
	}
	return time.Duration(min(seconds, int(maxUploadTimeout/time.Second))) * time.Second
}

// gc's wirePublishFileReceipt forwards FileID but drops message_id and
// metadata. The CLI can recover just these facts on the private listener.
// Never include the request, a URL, or a transport error in this projection.
type fileShare struct {
	FileID       string `json:"file_id"`
	Channel      string `json:"conversation_id"`
	ThreadTS     string `json:"thread_ts"`
	MessageID    string `json:"message_id,omitempty"`
	Status       string `json:"status"`
	Marker       string `json:"reference_marker,omitempty"`
	expires      time.Time
	oldest       int64
	recheckAfter time.Time
}

type uploadEntry struct {
	fingerprint [sha256.Size]byte
	done        chan struct{}
	receipt     publishFileReceipt
	expires     time.Time
}

// Each key has a single writer, including during re-verification. In-flight
// entries have no expiry. The mutex never covers a Slack call.
type uploadCache struct {
	mu     sync.Mutex
	keys   map[string]*uploadEntry
	shares map[string]fileShare
	now    func() time.Time
}

func newUploadCache() *uploadCache {
	return &uploadCache{keys: make(map[string]*uploadEntry), shares: make(map[string]fileShare), now: time.Now}
}

func (c *uploadCache) lookup(w http.ResponseWriter, r *http.Request, token string) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	c.mu.Lock()
	share, ok := c.shares[q.Get("file_id")]
	now := c.now()
	if !ok || !now.Before(share.expires) || share.Channel != q.Get("conversation_id") || share.ThreadTS != q.Get("thread_ts") {
		c.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	// gc can replay its own keyed receipt without calling POST again.
	// Serve the initial lookup from memory. A later retry can discover
	// a delayed share with a short read, never a second upload.
	recheck := share.MessageID == "" && share.Marker != "" && !now.Before(share.recheckAfter)
	if recheck {
		share.recheckAfter = now.Add(time.Second)
		c.shares[share.FileID] = share
	}
	c.mu.Unlock()
	if recheck {
		ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
		defer cancel()
		if ts, err := readBackFile(ctx, token, share.Channel, share.ThreadTS, share.FileID, share.oldest); err == nil {
			share.MessageID, share.Status = ts, "confirmed"
			c.mu.Lock()
			if current, ok := c.shares[share.FileID]; ok && current.expires == share.expires {
				c.shares[share.FileID] = share
			}
			c.mu.Unlock()
		}
	}
	writeJSON(w, share)
}

// Bind the key to the request and the actual confined bytes. A different
// path with the same basename, or a replacement at the same path, conflicts.
// Transport metadata may differ between gc and a direct adapter request.
func uploadFingerprint(req publishFileRequest, data []byte) [sha256.Size]byte {
	req.Metadata = nil
	req.TimeoutSeconds = 0
	fields, _ := json.Marshal(req)
	digest := sha256.Sum256(data)
	return sha256.Sum256(append(fields, digest[:]...))
}

func (c *uploadCache) publish(ctx context.Context, token string, req publishFileRequest, data []byte) publishFileReceipt {
	key := req.IdempotencyKey
	var entry uploadEntry
	var expires time.Time
	if key != "" {
		entry.fingerprint = uploadFingerprint(req, data)
		entry.done = make(chan struct{})
		c.mu.Lock()
		old := c.keys[key]
		if old != nil && (old.expires.IsZero() || c.now().Before(old.expires)) {
			if old.fingerprint != entry.fingerprint {
				c.mu.Unlock()
				return publishFileReceipt{Conversation: req.Conversation, FailureKind: "permanent", Error: "idempotency key already used for a different upload"}
			}
			if old.expires.IsZero() || old.receipt.MessageID != "" {
				c.mu.Unlock()
				select {
				case <-old.done:
					return old.receipt
				case <-ctx.Done():
					return publishFileReceipt{Conversation: req.Conversation, FailureKind: "transient", Error: "upload still in progress; check before resending"}
				}
			}
			// A private lookup may have confirmed a gc replay already.
			if share := c.shares[old.receipt.FileID]; share.MessageID != "" && share.expires == old.expires {
				receipt := old.receipt
				receipt.MessageID, receipt.Status = share.MessageID, share.Status
				c.mu.Unlock()
				return receipt
			}
			// A completed but unconfirmed upload can only be read again.
			entry.receipt = old.receipt
			expires = old.expires
		}
		c.keys[key] = &entry
		c.mu.Unlock()
	}

	receipt := entry.receipt
	if receipt.FileID == "" {
		receipt = sendFile(ctx, token, req, data)
	}
	if receipt.FileID != "" && ctx.Err() == nil {
		ts, err := readBackFile(ctx, token, req.Conversation.ConversationID, req.ReplyToMessageID, receipt.FileID, receipt.oldest)
		if err == nil {
			receipt.Delivered = true
			receipt.MessageID = ts
			receipt.Status = "confirmed"
			receipt.FailureKind, receipt.Error = "", ""
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if expires.IsZero() {
		expires = now.Add(publishDedupTTL)
	}
	entry.expires = expires
	if receipt.Delivered {
		if share := c.shares[receipt.FileID]; share.MessageID != "" && share.expires == expires {
			receipt.MessageID, receipt.Status = share.MessageID, share.Status
		}
		c.shares[receipt.FileID] = fileShare{
			FileID: receipt.FileID, Channel: req.Conversation.ConversationID, ThreadTS: req.ReplyToMessageID,
			MessageID: receipt.MessageID, Status: receipt.Status, Marker: receipt.Marker, expires: entry.expires,
			oldest: receipt.oldest, recheckAfter: now.Add(time.Second),
		}
	}
	if key != "" {
		entry.receipt = receipt
		if receipt.FileID == "" {
			// No completion was attempted, or Slack explicitly refused it.
			delete(c.keys, key)
		}
		close(entry.done)
	}
	for k, e := range c.keys {
		if !e.expires.IsZero() && !now.Before(e.expires) {
			delete(c.keys, k)
		}
	}
	for id, share := range c.shares {
		if !now.Before(share.expires) {
			delete(c.shares, id)
		}
	}
	return receipt
}

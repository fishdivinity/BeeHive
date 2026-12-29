package write

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
)

type tokenTestCache struct {
	mu            sync.Mutex
	data          []byte
	reservedLease string
	consumed      bool
	commits       int
	releases      int
}

func (c *tokenTestCache) ReserveImage(userID, imageID string) ([]byte, string, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.consumed || c.reservedLease != "" || userID != testUser1 || imageID != "img-1" {
		return nil, "", "", false
	}
	c.reservedLease = "lease-1"
	return c.data, "image/png", "lease-1", true
}

func (c *tokenTestCache) CommitImage(lease string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reservedLease != lease || lease == "" {
		return false
	}
	c.reservedLease = ""
	c.consumed = true
	c.commits++
	return true
}

func (c *tokenTestCache) ReleaseImage(lease string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reservedLease != lease || lease == "" {
		return false
	}
	c.reservedLease = ""
	c.releases++
	return true
}

type tokenTestResolver struct {
	failOnce bool
}

func (r *tokenTestResolver) ResolveImageToAttachment(ctx context.Context, tx *sql.Tx, ledgerID, userID, imageID, mimeType string, data []byte) (string, error) {
	if r.failOnce {
		r.failOnce = false
		return "", errors.New("synthetic attachment failure")
	}
	const id = "att-1"
	_, err := tx.ExecContext(ctx, `
		INSERT INTO attachment_files
			(id, ledger_id, user_id, sha256, size_bytes, mime_type, file_name, storage_path, attachment_kind, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'screenshot.png', '/tmp/att-1.png', 'transaction', '2026-12-20T12:00:00.000000+00:00')`,
		id, ledgerID, userID, "sha-1", len(data), mimeType)
	if err != nil {
		return "", err
	}
	return id, nil
}

func TestBatchImageLeaseSurvivesRollbackAndCommitsOnSuccess(t *testing.T) {
	cache := &tokenTestCache{data: []byte("image-bytes")}
	resolver := &tokenTestResolver{failOnce: true}
	env := newTestEnv(t, WithImageCache(cache), WithAttachmentResolver(resolver))
	sc := env.scope("")
	sc.Path = "/api/v1/write/ledgers/L1/transactions/batch"
	items := []map[string]any{batchItem(map[string]any{"note": "lease"})}
	dto := batchCreateDTO(0, items, false, nil, "img-1", "zh")

	if _, err := env.eng.BatchCreateTransactions(env.ctx, sc, dto); err == nil {
		t.Fatal("first batch should fail after reserving image")
	}
	cache.mu.Lock()
	if cache.releases != 1 || cache.reservedLease != "" || cache.consumed {
		t.Fatalf("after rollback: releases=%d lease=%q consumed=%v", cache.releases, cache.reservedLease, cache.consumed)
	}
	cache.mu.Unlock()

	res, err := env.eng.BatchCreateTransactions(env.ctx, sc, dto)
	if err != nil {
		t.Fatalf("retry batch: %v", err)
	}
	if res.AttachmentID == nil || *res.AttachmentID != "att-1" {
		t.Fatalf("retry attachment = %v", res.AttachmentID)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.commits != 1 || cache.reservedLease != "" || !cache.consumed {
		t.Fatalf("after commit: commits=%d lease=%q consumed=%v", cache.commits, cache.reservedLease, cache.consumed)
	}
}

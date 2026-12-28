package attach

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// DefaultImageCacheTTL 对齐上游 image_cache._TTL_SECONDS（30 分钟）。
const DefaultImageCacheTTL = 30 * time.Minute

type cachedImage struct {
	data      []byte
	mimeType  string
	userID    string
	expiresAt time.Time
}

// ImageCache 是进程内一次性图片缓存（batch attach_image_id 的消费侧与落盘侧）。
// key 是 uuid4 hex；TTL 30 分钟；Consume 一次即删并校验 user_id。
// 它同时满足 write.ImageCache 与 write.AttachmentResolver 的接口形状。
type ImageCache struct {
	store   *store.Store
	root    string
	clock   func() time.Time
	ttl     time.Duration
	mu      sync.Mutex
	entries map[string]cachedImage
}

// NewImageCache 构造图片缓存/落盘器。root 默认 ./data/attachments。
func NewImageCache(st *store.Store, root string, clock func() time.Time, ttl time.Duration) *ImageCache {
	if clock == nil {
		clock = time.Now
	}
	if ttl <= 0 {
		ttl = DefaultImageCacheTTL
	}
	if strings.TrimSpace(root) == "" {
		root = defaultRoot
	}
	return &ImageCache{
		store:   st,
		root:    root,
		clock:   clock,
		ttl:     ttl,
		entries: map[string]cachedImage{},
	}
}

func (c *ImageCache) now() time.Time { return c.clock().UTC() }

func (c *ImageCache) evictExpiredLocked(now time.Time) {
	for k, v := range c.entries {
		if v.expiresAt.Before(now) {
			delete(c.entries, k)
		}
	}
}

// StoreImage 缓存图片字节并返回随机 image_id（uuid4 hex）。
func (c *ImageCache) StoreImage(userID, mimeType string, data []byte) string {
	if c == nil {
		return ""
	}
	id := uuid4Hex()
	now := c.now()
	c.mu.Lock()
	c.evictExpiredLocked(now)
	c.entries[id] = cachedImage{
		data:      append([]byte(nil), data...),
		mimeType:  mimeType,
		userID:    userID,
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
	return id
}

// ConsumeImage 取出并删除缓存条目；不存在、过期或 user 不匹配返回 ok=false。
func (c *ImageCache) ConsumeImage(_ context.Context, userID, imageID string) ([]byte, string, bool) {
	if c == nil || imageID == "" {
		return nil, "", false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictExpiredLocked(now)
	entry, ok := c.entries[imageID]
	if !ok {
		return nil, "", false
	}
	if entry.userID != userID {
		// 不删他人的条目：仅拒绝当前调用方。
		return nil, "", false
	}
	delete(c.entries, imageID)
	return entry.data, entry.mimeType, true
}

// PeekImage 查看但不消费（测试/未来重识别用）。
func (c *ImageCache) PeekImage(userID, imageID string) ([]byte, string, bool) {
	if c == nil {
		return nil, "", false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictExpiredLocked(now)
	entry, ok := c.entries[imageID]
	if !ok || entry.userID != userID {
		return nil, "", false
	}
	return entry.data, entry.mimeType, true
}

// Clear 清空缓存。
func (c *ImageCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = map[string]cachedImage{}
	c.mu.Unlock()
}

func screenshotExt(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".bin"
	}
}

// ResolveImageToAttachment 把缓存图片落为正式 transaction attachment（同事务入库）。
// 按 (ledger_id, sha256) 去重；写盘路径
// <root>/<ledger.user_id>/<ledger.external_id>/<sha[:2]>/<uuid4hex>_screenshot<ext>。
func (c *ImageCache) ResolveImageToAttachment(ctx context.Context, tx *sql.Tx, ledgerID, userID, _ string, mimeType string, data []byte) (string, error) {
	if c == nil || c.store == nil {
		return "", errors.New("图片落盘器未初始化")
	}
	var ownerID, externalID string
	err := tx.QueryRowContext(ctx, `SELECT user_id, external_id FROM ledgers WHERE id = ?`, ledgerID).Scan(&ownerID, &externalID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrLedgerNotFound
	}
	if err != nil {
		return "", fmt.Errorf("读账本：%w", err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	var existingID string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM attachment_files WHERE ledger_id = ? AND sha256 = ? LIMIT 1`,
		ledgerID, sha).Scan(&existingID)
	if err == nil {
		return existingID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("查重图片附件：%w", err)
	}

	fileName := "screenshot" + screenshotExt(mimeType)
	storageDir, err := secureJoin(expandRoot(c.root), ownerID, externalID, sha[:2])
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return "", fmt.Errorf("创建截图附件目录：%w", err)
	}
	id := uuid4Hex()
	storagePath, err := secureJoin(storageDir, id+"_"+fileName)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(storagePath, data, 0o644); err != nil {
		return "", fmt.Errorf("写截图附件：%w", err)
	}
	TrackCreatedFile(ctx, storagePath)

	var mimeArg any
	if strings.TrimSpace(mimeType) != "" {
		mimeArg = mimeType
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO attachment_files
			(id, ledger_id, user_id, sha256, size_bytes, mime_type, file_name, storage_path, attachment_kind, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'transaction', ?)`,
		id, ledgerID, userID, sha, len(data), mimeArg, fileName, storagePath, store.FormatTime(c.now())); err != nil {
		_ = os.Remove(storagePath)
		return "", fmt.Errorf("写截图附件行：%w", err)
	}
	return id, nil
}

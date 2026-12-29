package attach

import (
	"container/list"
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

const (
	// DefaultImageCacheTTL 对齐上游 image_cache._TTL_SECONDS（30 分钟）。
	DefaultImageCacheTTL = 30 * time.Minute
	// DefaultImageCacheMaxBytes bounds the process-wide cached image bytes.
	// A single parse-tx-image upload is capped at 5 MiB, so the default keeps
	// roughly twelve largest images without letting an unconsumed cache grow
	// with process lifetime.
	DefaultImageCacheMaxBytes int64 = 64 << 20
	// DefaultImageCacheSweepInterval is how often expired entries are evicted
	// without waiting for a Store/Consume/Peek call.
	DefaultImageCacheSweepInterval = time.Minute
)

type cachedImage struct {
	data          []byte
	mimeType      string
	userID        string
	expiresAt     time.Time
	reserved      bool
	reservedUntil time.Time
	lease         string
	bytes         int64
	element       *list.Element
}

// ImageCache 是进程内一次性图片缓存（batch attach_image_id 的消费侧与落盘侧）。
// key 是 uuid4 hex；TTL 30 分钟；Consume 一次即删并校验 user_id。
// 条目按最近使用顺序排列，总字节超过预算时从最久未使用项开始淘汰；过期项由
// 惰性检查与后台清理共同移除。所有方法并发安全。
// 它同时满足 write.ImageCache 与 write.AttachmentResolver 的接口形状。
type ImageCache struct {
	store      *store.Store
	root       string
	clock      func() time.Time
	ttl        time.Duration
	maxBytes   int64
	sweepEvery time.Duration
	mu         sync.Mutex
	entries    map[string]*cachedImage
	order      *list.List // front = most recently used; values are cache keys
	leases     map[string]string
	totalBytes int64
	stop       chan struct{}
	done       chan struct{}
	closed     bool
}

// ImageCacheOption 配置图片缓存上限与后台清理节奏。
type ImageCacheOption func(*ImageCache)

// WithImageCacheMaxBytes 设置缓存总字节上限；非正值忽略。
func WithImageCacheMaxBytes(maxBytes int64) ImageCacheOption {
	return func(c *ImageCache) {
		if maxBytes > 0 {
			c.maxBytes = maxBytes
		}
	}
}

// WithImageCacheSweepInterval 设置后台过期清理间隔；非正值忽略。
func WithImageCacheSweepInterval(interval time.Duration) ImageCacheOption {
	return func(c *ImageCache) {
		if interval > 0 {
			c.sweepEvery = interval
		}
	}
}

// NewImageCache 构造图片缓存/落盘器。root 默认 ./data/attachments。
func NewImageCache(st *store.Store, root string, clock func() time.Time, ttl time.Duration, opts ...ImageCacheOption) *ImageCache {
	if clock == nil {
		clock = time.Now
	}
	if ttl <= 0 {
		ttl = DefaultImageCacheTTL
	}
	if strings.TrimSpace(root) == "" {
		root = defaultRoot
	}
	c := &ImageCache{
		store:      st,
		root:       root,
		clock:      clock,
		ttl:        ttl,
		maxBytes:   DefaultImageCacheMaxBytes,
		sweepEvery: DefaultImageCacheSweepInterval,
		entries:    map[string]*cachedImage{},
		order:      list.New(),
		leases:     map[string]string{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func (c *ImageCache) now() time.Time { return c.clock().UTC() }

func (c *ImageCache) removeLocked(key string) {
	entry, ok := c.entries[key]
	if !ok {
		return
	}
	delete(c.entries, key)
	c.totalBytes -= entry.bytes
	if entry.lease != "" && c.leases != nil {
		delete(c.leases, entry.lease)
	}
	if c.order != nil && entry.element != nil {
		c.order.Remove(entry.element)
	}
}

// pruneExpiredLocked 移除过期条目；只在持有 c.mu 时调用。
func (c *ImageCache) pruneExpiredLocked(now time.Time) {
	for key, entry := range c.entries {
		if entry.reserved {
			if !entry.reservedUntil.IsZero() && entry.reservedUntil.Before(now) {
				c.removeLocked(key)
			}
			continue
		}
		if entry.expiresAt.Before(now) {
			c.removeLocked(key)
		}
	}
}

func (c *ImageCache) evictOldestLocked() bool {
	if c.order == nil {
		return false
	}
	for e := c.order.Back(); e != nil; e = e.Prev() {
		key, _ := e.Value.(string)
		entry, ok := c.entries[key]
		if ok && entry.reserved {
			continue
		}
		c.order.Remove(e)
		if ok {
			delete(c.entries, key)
			c.totalBytes -= entry.bytes
		}
		return true
	}
	return false
}

func (c *ImageCache) ensureJanitorLocked() {
	if c.closed || c.stop != nil {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	c.stop = stop
	c.done = done
	interval := c.sweepEvery
	if interval <= 0 {
		interval = time.Millisecond
	}
	go c.janitor(stop, done, interval)
}

func (c *ImageCache) janitor(stop, done chan struct{}, interval time.Duration) {
	defer close(done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			c.mu.Lock()
			c.pruneExpiredLocked(c.now())
			empty := len(c.entries) == 0
			if empty {
				// 没有条目时退出后台协程；下次 StoreImage 会重新启动。
				if c.stop == stop {
					c.stop = nil
					c.done = nil
				}
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
		}
	}
}

// StoreImage 缓存图片字节并返回随机 image_id（uuid4 hex）。数据超过总预算时
// 不缓存并返回空 id；预算不足时按 LRU 淘汰旧条目。
func (c *ImageCache) StoreImage(userID, mimeType string, data []byte) string {
	if c == nil {
		return ""
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ""
	}
	if int64(len(data)) > c.maxBytes {
		return ""
	}
	c.pruneExpiredLocked(now)
	for c.totalBytes+int64(len(data)) > c.maxBytes {
		if !c.evictOldestLocked() {
			return ""
		}
	}
	id := uuid4Hex()
	entry := &cachedImage{
		data:      append([]byte(nil), data...),
		mimeType:  mimeType,
		userID:    userID,
		expiresAt: now.Add(c.ttl),
		bytes:     int64(len(data)),
	}
	if c.order == nil {
		c.order = list.New()
	}
	entry.element = c.order.PushFront(id)
	c.entries[id] = entry
	c.totalBytes += entry.bytes
	c.ensureJanitorLocked()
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
	c.pruneExpiredLocked(now)
	entry, ok := c.entries[imageID]
	if !ok {
		return nil, "", false
	}
	if entry.reserved {
		return nil, "", false
	}
	if entry.userID != userID {
		// 不删他人的条目：仅拒绝当前调用方。
		return nil, "", false
	}
	c.removeLocked(imageID)
	return entry.data, entry.mimeType, true
}

// ReserveImage reserves a cached image for one in-flight write and returns its
// bytes, MIME type and a lease token. While reserved the entry cannot be
// consumed, reserved again or evicted; CommitImage removes it after the write
// commits, while ReleaseImage returns it for a retry. A reservation that is
// never committed or released expires with the cache TTL.
func (c *ImageCache) ReserveImage(userID, imageID string) (data []byte, mimeType, lease string, ok bool) {
	if c == nil || imageID == "" {
		return nil, "", "", false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredLocked(now)
	entry, ok := c.entries[imageID]
	if !ok || entry.userID != userID || entry.reserved {
		return nil, "", "", false
	}
	entry.reserved = true
	entry.lease = uuid4Hex()
	entry.reservedUntil = now.Add(c.ttl)
	if c.leases == nil {
		c.leases = map[string]string{}
	}
	c.leases[entry.lease] = imageID
	if c.order != nil && entry.element != nil {
		c.order.MoveToFront(entry.element)
	}
	return entry.data, entry.mimeType, entry.lease, true
}

// CommitImage consumes a reservation and removes the cached image. It returns
// false when the lease is unknown, expired or already settled.
func (c *ImageCache) CommitImage(lease string) bool {
	if c == nil || lease == "" {
		return false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredLocked(now)
	imageID, ok := c.leases[lease]
	if !ok {
		return false
	}
	entry, ok := c.entries[imageID]
	if !ok || entry.lease != lease {
		delete(c.leases, lease)
		return false
	}
	c.removeLocked(imageID)
	return true
}

// ReleaseImage returns a reserved image to the cache for a retry with a fresh
// TTL. It returns false when the lease is unknown, expired or already settled.
func (c *ImageCache) ReleaseImage(lease string) bool {
	if c == nil || lease == "" {
		return false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredLocked(now)
	imageID, ok := c.leases[lease]
	if !ok {
		return false
	}
	entry, ok := c.entries[imageID]
	if !ok || entry.lease != lease {
		delete(c.leases, lease)
		return false
	}
	delete(c.leases, lease)
	entry.reserved = false
	entry.lease = ""
	entry.reservedUntil = time.Time{}
	entry.expiresAt = now.Add(c.ttl)
	if c.order != nil && entry.element != nil {
		c.order.MoveToFront(entry.element)
	}
	return true
}

// PeekImage 查看但不消费（测试/未来重识别用），并把条目标记为最近使用。
func (c *ImageCache) PeekImage(userID, imageID string) ([]byte, string, bool) {
	if c == nil {
		return nil, "", false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredLocked(now)
	entry, ok := c.entries[imageID]
	if !ok || entry.userID != userID {
		return nil, "", false
	}
	if c.order != nil && entry.element != nil {
		c.order.MoveToFront(entry.element)
	}
	return entry.data, entry.mimeType, true
}

func (c *ImageCache) stopJanitorLocked() (stop, done chan struct{}) {
	stop, done = c.stop, c.done
	c.stop, c.done = nil, nil
	return stop, done
}

// Clear 清空缓存并停止后台清理协程；之后仍可继续 StoreImage。
func (c *ImageCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = map[string]*cachedImage{}
	c.order = list.New()
	c.leases = map[string]string{}
	c.totalBytes = 0
	stop, done := c.stopJanitorLocked()
	c.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
}

// Close 清空缓存并停止后台清理；关闭后 StoreImage 返回空 id。可重复调用。
func (c *ImageCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.entries = map[string]*cachedImage{}
	c.order = list.New()
	c.leases = map[string]string{}
	c.totalBytes = 0
	stop, done := c.stopJanitorLocked()
	c.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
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
	storageDir, err := secureJoin(ResolveStorageRoot(c.root), ownerID, externalID, sha[:2])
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

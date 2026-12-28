// Package attach 实现附件文件存储、上传去重、下载授权、分类图标、头像之外
// 的附件引用计数与延迟 GC，以及批量记账的图片缓存/落盘。
package attach

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

// 附件端点的稳定错误，路由层映射到契约状态码与文案。
var (
	ErrLedgerNotFound  = errors.New("Ledger not found")
	ErrFileEmpty       = errors.New("Attachment file is empty")
	ErrUploadTooLarge  = errors.New("Attachment upload too large")
	ErrNotFound        = errors.New("Attachment not found")
	ErrAccessForbidden = errors.New("Attachment access forbidden")
	ErrFileMissing     = errors.New("Attachment file missing")
	ErrCannotPreview   = errors.New("Attachment format cannot be previewed")
)

const (
	// DefaultUploadBytes 对应 ATTACHMENT_MAX_UPLOAD_BYTES 默认值 64 MiB。
	DefaultUploadBytes int64 = 64 << 20
	defaultRoot              = "./data/attachments"
)

// Attachment 是 attachment_files 的一行。
type Attachment struct {
	ID             string
	LedgerID       sql.NullString
	UserID         string
	SHA256         string
	SizeBytes      int64
	MimeType       sql.NullString
	FileName       sql.NullString
	StoragePath    string
	AttachmentKind string
	CreatedAt      time.Time
}

// ExistsItem 对应 batch-exists 的单项。
type ExistsItem struct {
	SHA256   string  `json:"sha256"`
	Exists   bool    `json:"exists"`
	FileID   *string `json:"file_id"`
	Size     *int64  `json:"size"`
	MimeType *string `json:"mime_type"`
}

// Download 是下载授权通过后的文件描述。
type Download struct {
	Path     string
	FileName string
	MimeType string
	SHA256   string
}

// Option 配置 Service。
type Option func(*Service)

// WithRoot 注入附件根目录（ATTACHMENT_STORAGE_DIR）。
func WithRoot(root string) Option {
	return func(s *Service) {
		if strings.TrimSpace(root) != "" {
			s.root = root
		}
	}
}

// WithMaxUploadBytes 注入单个附件上限。
func WithMaxUploadBytes(limit int64) Option {
	return func(s *Service) {
		if limit > 0 {
			s.maxUploadBytes = limit
		}
	}
}

// WithClock 注入时钟（created_at 与 GC 截止时间）。
func WithClock(clock func() time.Time) Option {
	return func(s *Service) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithLogger 注入日志。
func WithLogger(logger *slog.Logger) Option {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// Service 是附件域运行时。并发安全：只持只读配置与 store 句柄。
type Service struct {
	store          *store.Store
	root           string
	maxUploadBytes int64
	clock          func() time.Time
	logger         *slog.Logger
}

// New 构造附件服务。
func New(st *store.Store, opts ...Option) *Service {
	s := &Service{
		store:          st,
		root:           defaultRoot,
		maxUploadBytes: DefaultUploadBytes,
		clock:          time.Now,
		logger:         loggingring.Named(slog.Default(), loggingring.NameAttachments),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Root 返回展开后的附件根目录绝对路径。
func (s *Service) Root() string { return expandRoot(s.root) }

// MaxUploadBytes 返回附件大小上限。
func (s *Service) MaxUploadBytes() int64 { return s.maxUploadBytes }

func (s *Service) now() time.Time { return s.clock().UTC() }

func expandRoot(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = defaultRoot
	}
	if raw == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			raw = home
		}
	} else if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			raw = filepath.Join(home, raw[2:])
		}
	}
	if abs, err := filepath.Abs(raw); err == nil {
		return abs
	}
	return raw
}

// SafeFileName 对齐上游 attachments._safe_file_name，并移除路径分隔符与控制字符。
// 只保留 basename，去空白与控制字符，空或 "."/".." 回退 attachment.bin，截断到 255。
func SafeFileName(raw string) string {
	value := strings.TrimSpace(raw)
	if idx := strings.LastIndexAny(value, `/\`); idx >= 0 {
		value = value[idx+1:]
	}
	var b strings.Builder
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	value = strings.TrimSpace(b.String())
	if value == "" || value == "." || value == ".." {
		return "attachment.bin"
	}
	runes := []rune(value)
	if len(runes) > 255 {
		runes = runes[:255]
	}
	value = string(runes)
	// 文件系统单个组件按字节限 255；超长 UTF-8 名逐步截断到字节边界。
	for len(value) > 255 {
		runes = runes[:len(runes)-1]
		value = string(runes)
	}
	if value == "" || value == "." || value == ".." {
		return "attachment.bin"
	}
	return value
}

// randomHex 生成 32 位小写 hex（等价 uuid4().hex）。
func randomHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (8 * (i % 8)))
		}
	}
	return hex.EncodeToString(b[:])
}

func uuid4Hex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return randomHex()
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:])
}

// secureJoin 在 root 内拼路径，并拒绝任何越出 root 的结果。
func secureJoin(root string, elems ...string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	parts := append([]string{absRoot}, elems...)
	target := filepath.Join(parts...)
	rel, err := filepath.Rel(absRoot, target)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("附件路径越出存储根目录")
	}
	return target, nil
}

func parseDBTime(raw string) time.Time {
	if t, err := store.ParseTime(raw); err == nil {
		return t.UTC()
	}
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func scanAttachment(row interface{ Scan(...any) error }) (*Attachment, error) {
	var (
		a            Attachment
		ledgerID     sql.NullString
		mime, fname  sql.NullString
		storagePath  string
		kind         sql.NullString
		createdAtRaw string
	)
	if err := row.Scan(&a.ID, &ledgerID, &a.UserID, &a.SHA256, &a.SizeBytes,
		&mime, &fname, &storagePath, &kind, &createdAtRaw); err != nil {
		return nil, err
	}
	a.LedgerID = ledgerID
	a.MimeType = mime
	a.FileName = fname
	a.StoragePath = storagePath
	a.AttachmentKind = kind.String
	if a.AttachmentKind == "" {
		a.AttachmentKind = "transaction"
	}
	a.CreatedAt = parseDBTime(createdAtRaw)
	return &a, nil
}

const attachmentColumns = `id, ledger_id, user_id, sha256, size_bytes,
	mime_type, file_name, storage_path, attachment_kind, created_at`

type ledgerTarget struct {
	ID         string
	UserID     string
	ExternalID string
}

// resolveLedgerTx 按 external_id 查调用方可访问的账本：优先本人所有的账本，
// 其次才是作为成员加入的同名账本（不同用户可有相同 external_id）；不存在/非成员统一 404。
// 本人账本缺 ledger_members owner 行时按 owner 处理（旧库/恢复库），但空/未知角色仍 fail-closed。
// write=true 时还要求 owner/editor（共享账本 viewer 严格只读），
// 角色不足与不存在都返回 ErrLedgerNotFound，避免泄露账本存在性。
func resolveLedgerTx(ctx context.Context, tx *sql.Tx, userID, externalID string, write bool) (*ledgerTarget, error) {
	var (
		ref  ledgerTarget
		role string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT l.id, l.user_id, l.external_id, COALESCE(lm.role, 'owner')
		FROM ledgers l
		LEFT JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		WHERE l.external_id = ? AND (lm.user_id IS NOT NULL OR l.user_id = ?)
		ORDER BY CASE WHEN l.user_id = ? THEN 0 ELSE 1 END, l.created_at ASC, l.id ASC
		LIMIT 1`, userID, externalID, userID, userID).Scan(&ref.ID, &ref.UserID, &ref.ExternalID, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLedgerNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("读账本：%w", err)
	}
	if write && !store.CanWriteLedgerRole(role) {
		return nil, ErrLedgerNotFound
	}
	return &ref, nil
}

// Upload 上传交易附件：先解析账本（404），再校验空/超限，按 (ledger_id,sha256) 去重。
func (s *Service) Upload(ctx context.Context, userID, ledgerExternalID, fileName, mimeType string, data []byte) (*Attachment, error) {
	var out *Attachment
	var writtenPath string
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := resolveLedgerTx(ctx, tx, userID, ledgerExternalID, true)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return ErrFileEmpty
		}
		if int64(len(data)) > s.maxUploadBytes {
			return ErrUploadTooLarge
		}
		sum := sha256.Sum256(data)
		sha := hex.EncodeToString(sum[:])
		existing, err := scanAttachment(tx.QueryRowContext(ctx, `
			SELECT `+attachmentColumns+` FROM attachment_files
			WHERE ledger_id = ? AND sha256 = ?
			LIMIT 1`, ledger.ID, sha))
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("查重附件：%w", err)
		}

		safeName := SafeFileName(fileName)
		storageDir, err := secureJoin(s.Root(), ledger.UserID, ledger.ExternalID, sha[:2])
		if err != nil {
			return err
		}
		if err := os.MkdirAll(storageDir, 0o755); err != nil {
			return fmt.Errorf("创建附件目录：%w", err)
		}
		storagePath, err := secureJoin(storageDir, uuid4Hex()+"_"+safeName)
		if err != nil {
			return err
		}
		if err := os.WriteFile(storagePath, data, 0o644); err != nil {
			return fmt.Errorf("写附件文件：%w", err)
		}
		writtenPath = storagePath

		id := uuid4Hex()
		now := s.now()
		createdText := store.FormatTime(now)
		var mimeArg any
		if strings.TrimSpace(mimeType) != "" {
			mimeArg = mimeType
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachment_files
				(id, ledger_id, user_id, sha256, size_bytes, mime_type, file_name, storage_path, attachment_kind, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'transaction', ?)`,
			id, ledger.ID, userID, sha, len(data), mimeArg, safeName, storagePath, createdText); err != nil {
			return fmt.Errorf("写附件行：%w", err)
		}
		row, err := scanAttachment(tx.QueryRowContext(ctx, `
			SELECT `+attachmentColumns+` FROM attachment_files WHERE id = ?`, id))
		if err != nil {
			return fmt.Errorf("读回附件行：%w", err)
		}
		out = row
		return nil
	})
	if err != nil {
		if writtenPath != "" {
			_ = os.Remove(writtenPath)
		}
		return nil, err
	}
	return out, nil
}

// UploadCategoryIcon 上传分类图标：user-global，ledger_id=NULL，按 (user_id, kind, sha256) 去重。
func (s *Service) UploadCategoryIcon(ctx context.Context, userID, fileName, mimeType string, data []byte) (*Attachment, error) {
	var out *Attachment
	var writtenPath string
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		if len(data) == 0 {
			return ErrFileEmpty
		}
		if int64(len(data)) > s.maxUploadBytes {
			return ErrUploadTooLarge
		}
		sum := sha256.Sum256(data)
		sha := hex.EncodeToString(sum[:])
		existing, err := scanAttachment(tx.QueryRowContext(ctx, `
			SELECT `+attachmentColumns+` FROM attachment_files
			WHERE user_id = ? AND attachment_kind = 'category_icon' AND sha256 = ?
			LIMIT 1`, userID, sha))
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("查重分类图标：%w", err)
		}

		safeName := SafeFileName(fileName)
		storageDir, err := secureJoin(s.Root(), userID, "category-icons", sha[:2])
		if err != nil {
			return err
		}
		if err := os.MkdirAll(storageDir, 0o755); err != nil {
			return fmt.Errorf("创建分类图标目录：%w", err)
		}
		storagePath, err := secureJoin(storageDir, uuid4Hex()+"_"+safeName)
		if err != nil {
			return err
		}
		if err := os.WriteFile(storagePath, data, 0o644); err != nil {
			return fmt.Errorf("写分类图标文件：%w", err)
		}
		writtenPath = storagePath

		id := uuid4Hex()
		createdText := store.FormatTime(s.now())
		var mimeArg any
		if strings.TrimSpace(mimeType) != "" {
			mimeArg = mimeType
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachment_files
				(id, ledger_id, user_id, sha256, size_bytes, mime_type, file_name, storage_path, attachment_kind, created_at)
			VALUES (?, NULL, ?, ?, ?, ?, ?, ?, 'category_icon', ?)`,
			id, userID, sha, len(data), mimeArg, safeName, storagePath, createdText); err != nil {
			return fmt.Errorf("写分类图标行：%w", err)
		}
		row, err := scanAttachment(tx.QueryRowContext(ctx, `
			SELECT `+attachmentColumns+` FROM attachment_files WHERE id = ?`, id))
		if err != nil {
			return fmt.Errorf("读回分类图标行：%w", err)
		}
		out = row
		return nil
	})
	if err != nil {
		if writtenPath != "" {
			_ = os.Remove(writtenPath)
		}
		return nil, err
	}
	return out, nil
}

// BatchExists 按 sha256 查账本内已存在附件；输入 trim+lower、去空，按序返回。
func (s *Service) BatchExists(ctx context.Context, userID, ledgerExternalID string, shaList []string) ([]ExistsItem, error) {
	var items []ExistsItem
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := resolveLedgerTx(ctx, tx, userID, ledgerExternalID, false)
		if err != nil {
			return err
		}
		wanted := make([]string, 0, len(shaList))
		for _, raw := range shaList {
			if v := strings.ToLower(strings.TrimSpace(raw)); v != "" {
				wanted = append(wanted, v)
			}
		}
		items = make([]ExistsItem, 0, len(wanted))
		if len(wanted) == 0 {
			return nil
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(wanted)), ",")
		args := make([]any, 0, len(wanted)+1)
		args = append(args, ledger.ID)
		for _, sha := range wanted {
			args = append(args, sha)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, sha256, size_bytes, mime_type
			FROM attachment_files
			WHERE ledger_id = ? AND sha256 IN (`+placeholders+`)`, args...)
		if err != nil {
			return fmt.Errorf("查附件存在性：%w", err)
		}
		defer rows.Close()
		type hit struct {
			id, sha string
			size    int64
			mime    sql.NullString
		}
		bySha := map[string]hit{}
		for rows.Next() {
			var h hit
			if err := rows.Scan(&h.id, &h.sha, &h.size, &h.mime); err != nil {
				return fmt.Errorf("扫描附件存在性：%w", err)
			}
			if _, ok := bySha[h.sha]; !ok {
				bySha[h.sha] = h
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, sha := range wanted {
			item := ExistsItem{SHA256: sha}
			if h, ok := bySha[sha]; ok {
				item.Exists = true
				id := h.id
				size := h.size
				item.FileID = &id
				item.Size = &size
				if h.mime.Valid {
					mime := h.mime.String
					item.MimeType = &mime
				}
			}
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// DownloadAuthorized 校验下载权限并确认物理文件存在。
func (s *Service) DownloadAuthorized(ctx context.Context, caller *store.User, fileID string) (*Download, error) {
	if caller == nil {
		return nil, ErrAccessForbidden
	}
	var out *Download
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := scanAttachment(tx.QueryRowContext(ctx, `
			SELECT `+attachmentColumns+` FROM attachment_files WHERE id = ?`, fileID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("读附件：%w", err)
		}
		if !caller.IsAdmin {
			allowed := false
			if row.UserID == caller.ID {
				allowed = true
			} else if !row.LedgerID.Valid {
				// category_icon / user-global：caller 与上传者同属一个账本，
				// 且上传者在该账本里是 owner。
				var one int
				err := tx.QueryRowContext(ctx, `
					SELECT 1
					FROM ledger_members lm_caller
					JOIN ledger_members lm_owner ON lm_owner.ledger_id = lm_caller.ledger_id
					WHERE lm_caller.user_id = ? AND lm_owner.user_id = ? AND lm_owner.role = 'owner'
					LIMIT 1`, caller.ID, row.UserID).Scan(&one)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("查共享图标权限：%w", err)
				}
				allowed = err == nil
			} else {
				var one int
				err := tx.QueryRowContext(ctx, `
					SELECT 1 FROM ledger_members WHERE ledger_id = ? AND user_id = ? LIMIT 1`,
					row.LedgerID.String, caller.ID).Scan(&one)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("查附件账本权限：%w", err)
				}
				allowed = err == nil
			}
			if !allowed {
				return ErrAccessForbidden
			}
		}
		info, statErr := os.Stat(row.StoragePath)
		if statErr != nil || !info.Mode().IsRegular() {
			return ErrFileMissing
		}
		mime := "application/octet-stream"
		if row.MimeType.Valid && strings.TrimSpace(row.MimeType.String) != "" {
			mime = row.MimeType.String
		}
		name := row.FileName.String
		if strings.TrimSpace(name) == "" {
			name = filepath.Base(row.StoragePath)
		}
		out = &Download{Path: row.StoragePath, FileName: name, MimeType: mime, SHA256: row.SHA256}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

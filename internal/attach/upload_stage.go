package attach

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

var (
	errStagedUploadClosed  = errors.New("上传暂存文件已关闭")
	errInvalidStagedUpload = errors.New("上传暂存文件无效")
)

const stagedUploadStaleAfter = 24 * time.Hour

// StagedUpload 是附件流式上传的临时落盘会话：调用方把解码后的字节写入
// 临时文件，Close 之后交给 CommitStagedUpload 在短事务内去重并移入最终存储
// 位置。临时文件位于附件存储根的上传暂存目录，不对外暴露；Cleanup 会关闭并
// 删除尚未提交的临时文件。
type StagedUpload struct {
	svc    *Service
	file   *os.File
	path   string
	hash   hash.Hash
	size   int64
	closed bool
}

// NewStagedUpload 在附件存储根的暂存目录创建 0600 临时文件，并返回一个流式
// 写入会话。成功时调用方必须在结束时调用 Cleanup（CommitStagedUpload 也会在
// 返回前清理）。
func (s *Service) NewStagedUpload() (*StagedUpload, error) {
	if s == nil {
		return nil, errInvalidStagedUpload
	}
	stagingDir, err := secureJoin(s.Root(), UploadStagingDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建上传暂存目录：%w", err)
	}
	s.removeStaleStagedUploads(stagingDir)
	file, err := os.CreateTemp(stagingDir, "upload-*")
	if err != nil {
		return nil, fmt.Errorf("创建上传临时文件：%w", err)
	}
	return &StagedUpload{
		svc:  s,
		file: file,
		path: file.Name(),
		hash: sha256.New(),
	}, nil
}

// removeStaleStagedUploads 顺手清理异常退出遗留的旧暂存文件；只删除暂存目录
// 直属的普通文件，不跟随符号链接，也不影响新近写入的上传会话。
func (s *Service) removeStaleStagedUploads(stagingDir string) {
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		return
	}
	cutoff := s.now().Add(-stagedUploadStaleAfter)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(stagingDir, entry.Name()))
	}
}

// Write 追加写入暂存文件，并同步累计 SHA-256 与字节数。
func (u *StagedUpload) Write(p []byte) (int, error) {
	if u == nil || u.svc == nil || u.file == nil || u.closed {
		return 0, errStagedUploadClosed
	}
	n, err := u.file.Write(p)
	if n > 0 {
		_, _ = u.hash.Write(p[:n])
		u.size += int64(n)
	}
	return n, err
}

// Size 返回当前已写入的字节数。
func (u *StagedUpload) Size() int64 {
	if u == nil {
		return 0
	}
	return u.size
}

// Close 设置最终文件权限并关闭暂存文件，允许 CommitStagedUpload 提交。重复
// 调用返回 nil。
func (u *StagedUpload) Close() error {
	if u == nil || u.closed {
		return nil
	}
	u.closed = true
	if u.file == nil {
		return nil
	}
	chmodErr := u.file.Chmod(0o644)
	closeErr := u.file.Close()
	u.file = nil
	if chmodErr != nil {
		return chmodErr
	}
	return closeErr
}

// Cleanup 关闭并删除尚未提交的临时文件；提交成功后路径已被移走，调用无副作用。
func (u *StagedUpload) Cleanup() {
	if u == nil {
		return
	}
	if !u.closed && u.file != nil {
		_ = u.file.Close()
		u.file = nil
		u.closed = true
	}
	if u.path == "" {
		return
	}
	if err := os.Remove(u.path); err == nil || errors.Is(err, os.ErrNotExist) {
		u.path = ""
	}
}

func (u *StagedUpload) sha256Hex() string {
	if u == nil || u.hash == nil {
		return ""
	}
	return hex.EncodeToString(u.hash.Sum(nil))
}

// CommitStagedUpload 把已关闭的暂存文件提交为账本附件：在短事务内解析账本
// 权限、按 (ledger_id, sha256) 去重、移入最终存储路径并写入 attachment_files。
// 权限、去重、文件名与错误映射与 Upload 保持一致，但占用写事务的时间不再包含
// 大文件落盘；失败或去重命中时由 Cleanup 删除暂存文件。
func (s *Service) CommitStagedUpload(ctx context.Context, userID, ledgerExternalID, fileName, mimeType string, staged *StagedUpload) (*Attachment, error) {
	if staged == nil || staged.svc != s {
		return nil, errInvalidStagedUpload
	}
	defer staged.Cleanup()
	if staged.path == "" || !staged.closed {
		return nil, errInvalidStagedUpload
	}
	sha := staged.sha256Hex()
	size := staged.size

	var out *Attachment
	var writtenPath string
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := resolveLedgerTx(ctx, tx, userID, ledgerExternalID, true)
		if err != nil {
			return err
		}
		if size == 0 {
			return ErrFileEmpty
		}
		if size > s.maxUploadBytes {
			return ErrUploadTooLarge
		}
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
		if err := os.Rename(staged.path, storagePath); err != nil {
			return fmt.Errorf("写附件文件：%w", err)
		}
		staged.path = ""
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
			id, ledger.ID, userID, sha, size, mimeArg, safeName, storagePath, createdText); err != nil {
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

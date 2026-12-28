package profile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// 头像上传/下载错误，路由层映射到契约状态码与文案。
var (
	ErrAvatarFormatInvalid = errors.New("Profile avatar format invalid")
	ErrAvatarFileEmpty     = errors.New("Profile avatar file is empty")
	ErrAvatarTooLarge      = errors.New("Profile avatar upload too large")
	ErrAvatarNotFound      = errors.New("Profile avatar not found")
)

const avatarMaxBytes int64 = 1 << 20

// AvatarUploadOut 是 POST /profile/avatar 响应的最小视图。
type AvatarUploadOut struct {
	AvatarURL     string
	AvatarVersion int64
}

// AvatarFile 是头像下载结果。
type AvatarFile struct {
	Data     []byte
	MimeType string
	FileName string
}

// AvatarCacheControl 返回头像下载的 Cache-Control 头。
func AvatarCacheControl(hasVersion bool) string {
	if hasVersion {
		return "public, max-age=31536000, immutable"
	}
	return "no-cache"
}

// ResolveAvatarExtension 按 MIME 映射，无法映射时回退到文件名扩展名；都不匹配则格式非法。
func ResolveAvatarExtension(fileName, contentType string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(contentType)) {
	case "image/jpeg":
		return "jpg", nil
	case "image/png":
		return "png", nil
	case "image/webp":
		return "webp", nil
	}
	name := strings.ToLower(strings.TrimSpace(fileName))
	switch {
	case strings.HasSuffix(name, ".jpg") || strings.HasSuffix(name, ".jpeg"):
		return "jpg", nil
	case strings.HasSuffix(name, ".png"):
		return "png", nil
	case strings.HasSuffix(name, ".webp"):
		return "webp", nil
	}
	return "", ErrAvatarFormatInvalid
}

func expandRoot(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "./data/attachments"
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

func secureJoin(root string, elems ...string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(append([]string{absRoot}, elems...)...)
	rel, err := filepath.Rel(absRoot, target)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("头像路径越出存储根目录")
	}
	return target, nil
}

// UploadAvatar 写新头像文件、best-effort 删旧文件、avatar_version+1，无资料行则创建。
// 扩展名校验先于空/大小校验（对齐上游顺序）。
func (s *Service) UploadAvatar(ctx context.Context, userID, fileName, contentType string, data []byte) (*AvatarUploadOut, *Profile, error) {
	ext, err := ResolveAvatarExtension(fileName, contentType)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, ErrAvatarFileEmpty
	}
	if int64(len(data)) > avatarMaxBytes {
		return nil, nil, ErrAvatarTooLarge
	}

	root := expandRoot(s.root)
	storageDir, err := secureJoin(root, "profile-avatars", userID)
	if err != nil {
		return nil, nil, fmt.Errorf("头像目录非法：%w", err)
	}
	avatarFileID := "avatar_" + randomHex16() + "." + ext
	storagePath, err := secureJoin(storageDir, avatarFileID)
	if err != nil {
		return nil, nil, fmt.Errorf("头像文件名非法：%w", err)
	}
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("创建头像目录：%w", err)
	}
	if err := os.WriteFile(storagePath, data, 0o644); err != nil {
		return nil, nil, fmt.Errorf("写头像文件：%w", err)
	}

	var (
		out             *AvatarUploadOut
		updated         *Profile
		oldAvatarFileID string
	)
	err = s.store.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := readProfileRow(ctx, tx, userID)
		if err != nil {
			return err
		}
		nowText := store.FormatTime(s.now())
		if row == nil {
			row = &profileRow{}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO user_profiles
					(user_id, avatar_file_id, avatar_version, updated_at)
				VALUES (?, ?, 1, ?)`, userID, avatarFileID, nowText); err != nil {
				return fmt.Errorf("创建用户资料头像：%w", err)
			}
			row.avatarFileID = sql.NullString{String: avatarFileID, Valid: true}
			row.avatarVersion = sql.NullInt64{Int64: 1, Valid: true}
		} else {
			if row.avatarFileID.Valid {
				oldAvatarFileID = strings.TrimSpace(row.avatarFileID.String)
			}
			version := int64(0)
			if row.avatarVersion.Valid {
				version = row.avatarVersion.Int64
			}
			version++
			if _, err := tx.ExecContext(ctx, `
				UPDATE user_profiles SET avatar_file_id = ?, avatar_version = ?, updated_at = ?
				WHERE user_id = ?`, avatarFileID, version, nowText, userID); err != nil {
				return fmt.Errorf("更新用户资料头像：%w", err)
			}
			row.avatarFileID = sql.NullString{String: avatarFileID, Valid: true}
			row.avatarVersion = sql.NullInt64{Int64: version, Valid: true}
		}
		saved, err := readProfileRow(ctx, tx, userID)
		if err != nil {
			return err
		}
		version := int64(1)
		if saved != nil && saved.avatarVersion.Valid {
			version = saved.avatarVersion.Int64
		}
		updated = profileFromRow(userID, "", saved, s.avatarURL(userID, version))
		out = &AvatarUploadOut{
			AvatarURL:     s.avatarURL(userID, version),
			AvatarVersion: version,
		}
		return nil
	})
	if err != nil {
		_ = os.Remove(storagePath)
		return nil, nil, err
	}

	// best-effort 删除旧头像文件（只删 profile-avatars/<user_id> 下普通文件）。
	if oldAvatarFileID != "" && oldAvatarFileID != avatarFileID {
		oldPath, joinErr := secureJoin(storageDir, oldAvatarFileID)
		if joinErr == nil {
			if info, statErr := os.Stat(oldPath); statErr == nil && info.Mode().IsRegular() {
				_ = os.Remove(oldPath)
			}
		}
	}
	updated.AvatarFileID = avatarFileID
	return out, updated, nil
}

// DownloadAvatar 读取头像文件；缺资料行/无头像/文件缺失均返回 ErrAvatarNotFound。
func (s *Service) DownloadAvatar(ctx context.Context, userID string) (*AvatarFile, error) {
	var avatarFileID string
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := readProfileRow(ctx, tx, userID)
		if err != nil {
			return err
		}
		if row == nil || !row.avatarFileID.Valid || strings.TrimSpace(row.avatarFileID.String) == "" {
			return ErrAvatarNotFound
		}
		avatarFileID = strings.TrimSpace(row.avatarFileID.String)
		return nil
	})
	if err != nil {
		return nil, err
	}
	root := expandRoot(s.root)
	path, err := secureJoin(root, "profile-avatars", userID, avatarFileID)
	if err != nil {
		return nil, ErrAvatarNotFound
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrAvatarNotFound
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrAvatarNotFound
	}
	mime := guessAvatarMime(path)
	return &AvatarFile{Data: data, MimeType: mime, FileName: filepath.Base(path)}, nil
}

func guessAvatarMime(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

// ensure time import is referenced even if future edits trim usage
var _ = time.Now

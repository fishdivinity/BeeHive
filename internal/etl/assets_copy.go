package etl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// AssetPathRewrite 记录 --copy-assets 对目标 DB 绝对路径的改写。
type AssetPathRewrite struct {
	Table  string `json:"table"`
	Row    string `json:"row"`
	Column string `json:"column"`
	Old    string `json:"old"`
	New    string `json:"new"`
}

// UnmigratedAsset 记录源资产目录中未被 DB 引用、因而未复制的文件。
type UnmigratedAsset struct {
	Kind   string `json:"kind"` // 取值：attachments | backups
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// AssetCopyReport 是 --copy-assets 的执行与 loss/未迁移清单。
type AssetCopyReport struct {
	Enabled             bool               `json:"enabled"`
	TargetRoot          string             `json:"target_root,omitempty"`
	SourceAttachmentDir string             `json:"source_attachment_dir,omitempty"`
	TargetAttachmentDir string             `json:"target_attachment_dir,omitempty"`
	SourceBackupDir     string             `json:"source_backup_dir,omitempty"`
	TargetBackupDir     string             `json:"target_backup_dir,omitempty"`
	FilesCopied         int                `json:"files_copied"`
	FilesReused         int                `json:"files_reused"`
	BytesCopied         int64              `json:"bytes_copied"`
	Rewrites            []AssetPathRewrite `json:"rewrites,omitempty"`
	Unmigrated          []UnmigratedAsset  `json:"unmigrated,omitempty"`
	Notes               []string           `json:"notes,omitempty"`
}

type assetCopyLayout struct {
	TargetRoot          string
	TargetAttachmentDir string
	TargetBackupDir     string
	SourceAttachmentDir string
	SourceBackupDir     string
}

func layoutRootMaps(l assetCopyLayout) []AssetRootMap {
	var maps []AssetRootMap
	if l.SourceAttachmentDir != "" && l.TargetAttachmentDir != "" {
		maps = append(maps, AssetRootMap{SourceRoot: l.SourceAttachmentDir, TargetRoot: l.TargetAttachmentDir})
	}
	if l.SourceBackupDir != "" && l.TargetBackupDir != "" {
		maps = append(maps, AssetRootMap{SourceRoot: l.SourceBackupDir, TargetRoot: l.TargetBackupDir})
	}
	return maps
}

func absCleanDir(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	canon, err := canonicalizePath(p)
	if err != nil {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(p)
	}
	return canon
}

// resolveAssetCopyLayout 约定：目标附件根 = <target-asset-root>/attachments，
// 目标备份根 = <target-asset-root>/backups；默认 <--to 所在目录>/assets。
func resolveAssetCopyLayout(absTo string, opts Options) (assetCopyLayout, error) {
	targetBase := strings.TrimSpace(opts.TargetAssetRoot)
	if targetBase == "" {
		targetBase = filepath.Join(filepath.Dir(absTo), "assets")
	}
	canonBase, err := canonicalizePath(targetBase)
	if err != nil {
		return assetCopyLayout{}, fmt.Errorf("解析 --target-asset-root：%w", err)
	}
	layout := assetCopyLayout{
		TargetRoot:          canonBase,
		TargetAttachmentDir: filepath.Join(canonBase, "attachments"),
		TargetBackupDir:     filepath.Join(canonBase, "backups"),
		SourceAttachmentDir: absCleanDir(opts.AttachmentDir),
		SourceBackupDir:     absCleanDir(opts.BackupDir),
	}
	return validateAssetCopyLayout(layout)
}

// validateAssetCopyLayout 用真实路径重新校验隔离：目标根与源根不得相等/互为
// 祖先或子目录；目标根下 attachments/backups 若已是 symlink 解析到别处则拒绝；
// 目标子目录与源目录双向不得重叠，目标附件/备份互不重叠。
func validateAssetCopyLayout(layout assetCopyLayout) (assetCopyLayout, error) {
	if layout.TargetRoot == "" {
		return layout, fmt.Errorf("目标资产根为空")
	}
	targetRoot, err := canonicalizePath(layout.TargetRoot)
	if err != nil {
		return layout, fmt.Errorf("解析目标资产根：%w", err)
	}
	layout.TargetRoot = targetRoot
	layout.TargetAttachmentDir = filepath.Join(targetRoot, "attachments")
	layout.TargetBackupDir = filepath.Join(targetRoot, "backups")
	layout.SourceAttachmentDir = absCleanDir(layout.SourceAttachmentDir)
	layout.SourceBackupDir = absCleanDir(layout.SourceBackupDir)
	sources := []string{}
	if layout.SourceAttachmentDir != "" {
		sources = append(sources, layout.SourceAttachmentDir)
	}
	if layout.SourceBackupDir != "" {
		sources = append(sources, layout.SourceBackupDir)
	}
	for _, sr := range sources {
		if pathWithinDir(targetRoot, sr) || pathWithinDir(sr, targetRoot) {
			return layout, fmt.Errorf("--copy-assets 目标根 %s 与源资产目录 %s 重叠/互为祖先（源资产必须保持只读）", targetRoot, sr)
		}
	}
	// 目标 attachments/backups 若已存在 symlink，canonicalizePath 会解析到真实
	// 位置；任何解析偏离词法目标子目录（指向源/外部/根内其它目录）都拒绝。
	resolvedSubdir := func(name, lexical string) (string, error) {
		resolved, err := canonicalizePath(lexical)
		if err != nil {
			return "", fmt.Errorf("解析目标资产目录 %s：%w", lexical, err)
		}
		if !samePath(resolved, lexical) {
			return "", fmt.Errorf("%w：目标资产目录 %s 经 symlink 解析为 %s（拒绝）", errAssetSymlink, lexical, resolved)
		}
		return resolved, nil
	}
	checkAttach, err := resolvedSubdir("attachments", layout.TargetAttachmentDir)
	if err != nil {
		return layout, err
	}
	checkBackup, err := resolvedSubdir("backups", layout.TargetBackupDir)
	if err != nil {
		return layout, err
	}
	for _, tc := range []struct{ name, dir string }{{"attachments", checkAttach}, {"backups", checkBackup}} {
		for _, sr := range sources {
			if pathWithinDir(tc.dir, sr) || pathWithinDir(sr, tc.dir) {
				return layout, fmt.Errorf("--copy-assets 目标资产目录 %s (%s) 与源资产目录 %s 重叠（源资产必须保持只读）", tc.name, tc.dir, sr)
			}
		}
	}
	if pathWithinDir(checkAttach, checkBackup) || pathWithinDir(checkBackup, checkAttach) {
		return layout, fmt.Errorf("copy-assets 目标附件/备份目录重叠")
	}
	return layout, nil
}

func pathWithinDir(child, parent string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

type pendingAssetRewrite struct {
	table     string
	column    string
	rowKey    string
	where     string
	whereArgs []any
	oldPath   string
	newPath   string
}

// copyRunAssets 把 DB 引用的附件/备份/头像/自定义图标复制到目标根（源只读），
// 校验 size/sha256，改写目标库中落在源根内的绝对路径，并记录未复制项。
func copyRunAssets(ctx context.Context, db *sql.DB, opts Options, layout assetCopyLayout) (*AssetCopyReport, error) {
	rep := &AssetCopyReport{
		Enabled:             true,
		TargetRoot:          layout.TargetRoot,
		SourceAttachmentDir: layout.SourceAttachmentDir,
		TargetAttachmentDir: layout.TargetAttachmentDir,
		SourceBackupDir:     layout.SourceBackupDir,
		TargetBackupDir:     layout.TargetBackupDir,
	}
	rep.Notes = append(rep.Notes,
		"目标布局：附件根="+layout.TargetAttachmentDir+"，备份根="+layout.TargetBackupDir+"（由 --target-asset-root 或默认 <--to 所在目录>/assets 派生）",
		"源资产只读：只复制不移动/不删除；目标已存在且 sha256/size 一致的同一文件按幂等复用，内容不同则失败拒绝覆盖",
	)
	// 复制前再次用真实路径校验布局（防止预检后目标根/目录被换成 symlink）。
	validated, err := validateAssetCopyLayout(layout)
	if err != nil {
		return rep, err
	}
	layout = validated
	rep.TargetRoot = layout.TargetRoot
	rep.SourceAttachmentDir = layout.SourceAttachmentDir
	rep.TargetAttachmentDir = layout.TargetAttachmentDir
	rep.SourceBackupDir = layout.SourceBackupDir
	rep.TargetBackupDir = layout.TargetBackupDir

	var srcAttachRoot, srcBackupRoot *os.Root
	openSourceRoot := func(d, label string) (*os.Root, error) {
		if d == "" {
			return nil, nil
		}
		info, err := os.Lstat(d)
		if err != nil {
			return nil, fmt.Errorf("源资产目录不可用 %s：%w", d, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, fmt.Errorf("源资产路径不是真实目录：%s", d)
		}
		root, err := os.OpenRoot(d)
		if err != nil {
			return nil, fmt.Errorf("打开源资产根 %s：%w", label, err)
		}
		return root, nil
	}
	srcAttachRoot, err = openSourceRoot(layout.SourceAttachmentDir, "attachments")
	if err != nil {
		return rep, err
	}
	if srcAttachRoot != nil {
		defer func() { _ = srcAttachRoot.Close() }()
	}
	srcBackupRoot, err = openSourceRoot(layout.SourceBackupDir, "backups")
	if err != nil {
		return rep, err
	}
	if srcBackupRoot != nil {
		defer func() { _ = srcBackupRoot.Close() }()
	}

	if err := ensureCanonicalDir(layout.TargetRoot); err != nil {
		return rep, fmt.Errorf("准备目标资产根：%w", err)
	}
	validated, err = validateAssetCopyLayout(layout)
	if err != nil {
		return rep, err
	}
	layout = validated
	rep.TargetRoot = layout.TargetRoot
	rep.TargetAttachmentDir = layout.TargetAttachmentDir
	rep.TargetBackupDir = layout.TargetBackupDir
	targetRoot, err := os.OpenRoot(layout.TargetRoot)
	if err != nil {
		return rep, fmt.Errorf("打开目标资产根 %s：%w", layout.TargetRoot, err)
	}
	defer func() { _ = targetRoot.Close() }()
	if err := ensureRootDirNoSymlink(targetRoot, "attachments"); err != nil {
		return rep, fmt.Errorf("准备目标附件目录：%w", err)
	}
	if err := ensureRootDirNoSymlink(targetRoot, "backups"); err != nil {
		return rep, fmt.Errorf("准备目标备份目录：%w", err)
	}

	attCopied := map[string]bool{}
	bkpCopied := map[string]bool{}
	var pending []pendingAssetRewrite

	// copyOne 的所有读写都经 os.Root 句柄 + 逐级 Lstat 拒绝 symlink 组件，
	// 源/目标根固定为已解析真实根；只接受校验过的根内相对路径。
	copyOne := func(srcRootPath string, srcRoot *os.Root, dstRootPath string, targetRelPrefix string, rawPath, kind string, expectedSHA string, expectedSize int64, hasSize bool) (string, bool, bool, error) {
		if srcRoot == nil {
			return "", false, false, fmt.Errorf("%s 资产 %q 需要源资产目录（--attachment-dir/--backup-dir）", kind, rawPath)
		}
		if srcRootPath == "" || dstRootPath == "" {
			return "", false, false, fmt.Errorf("%s 资产 %q 缺少源/目标资产根", kind, rawPath)
		}
		p := strings.TrimSpace(rawPath)
		if p == "" {
			return "", false, false, fmt.Errorf("%s 资产路径为空", kind)
		}
		var rel string
		alreadyTarget := false
		needsRewrite := false
		if filepath.IsAbs(p) {
			if r, ok := relWithinRoot(srcRootPath, p); ok {
				rel = r
				needsRewrite = true
			} else if r, ok := relWithinRoot(dstRootPath, p); ok {
				rel = r
				alreadyTarget = true
			} else {
				return "", false, false, fmt.Errorf("%s 绝对路径 %q 不在源资产根 %s 内，无法复制/改写", kind, rawPath, srcRootPath)
			}
			clean, verr := validateAssetRelPath(rel)
			if verr != nil {
				return "", false, false, fmt.Errorf("%s 资产相对路径非法（%w）：%q", kind, verr, rawPath)
			}
			rel = clean
		} else {
			clean, verr := validateAssetRelPath(p)
			if verr != nil {
				return "", false, false, fmt.Errorf("%s 相对路径非法/越界：%q", kind, rawPath)
			}
			rel = clean
		}
		relSlash := filepath.ToSlash(rel)
		srcDisplay := filepath.Join(srcRootPath, rel)
		info, err := checkRootPathNoSymlink(srcRoot, relSlash)
		if err != nil {
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return "", false, false, fmt.Errorf("%s 源资产缺失 %s：%w", kind, srcDisplay, err)
			case errors.Is(err, errAssetSymlink):
				return "", false, false, fmt.Errorf("%s 源资产路径含 symlink（拒绝跟随复制）：%s（%w）", kind, srcDisplay, err)
			case errors.Is(err, errAssetBadComponent):
				return "", false, false, fmt.Errorf("%s 源资产路径中间组件不是目录：%s（%w）", kind, srcDisplay, err)
			default:
				return "", false, false, fmt.Errorf("%s 读取源资产 %s：%w", kind, srcDisplay, err)
			}
		}
		if !info.Mode().IsRegular() {
			return "", false, false, fmt.Errorf("%s 源资产不是普通文件：%s", kind, srcDisplay)
		}
		actualSize := info.Size()
		if hasSize && actualSize != expectedSize {
			return "", false, false, fmt.Errorf("%s 源资产大小与 DB 不符 %s：DB=%d 磁盘=%d", kind, srcDisplay, expectedSize, actualSize)
		}
		srcSHA, err := fileSHA256FromRoot(srcRoot, relSlash)
		if err != nil {
			return "", false, false, fmt.Errorf("计算源资产 sha256 %s：%w", srcDisplay, err)
		}
		if expectedSHA != "" && srcSHA != expectedSHA {
			return "", false, false, fmt.Errorf("%s 源资产 sha256 与 DB 不符 %s：DB=%s 磁盘=%s", kind, srcDisplay, expectedSHA, srcSHA)
		}
		fullRel := targetRelPrefix + "/" + relSlash
		dstDisplay := filepath.Join(dstRootPath, rel)
		if leaf, terr := checkRootPathNoSymlink(targetRoot, fullRel); terr == nil {
			if !leaf.Mode().IsRegular() {
				return "", false, false, fmt.Errorf("%s 目标路径已存在且不是普通文件：%s", kind, dstDisplay)
			}
			tSHA, serr := fileSHA256FromRoot(targetRoot, fullRel)
			if serr != nil {
				return "", false, false, fmt.Errorf("读取已存在目标资产 %s：%w", dstDisplay, serr)
			}
			if leaf.Size() != actualSize || tSHA != srcSHA {
				return "", false, false, fmt.Errorf("%s 目标已存在且内容不同（拒绝覆盖）：%s", kind, dstDisplay)
			}
			rep.FilesReused++
			if kind == "attachments" {
				attCopied[relSlash] = true
			} else {
				bkpCopied[relSlash] = true
			}
			return dstDisplay, needsRewrite && !alreadyTarget, true, nil
		} else if !errors.Is(terr, fs.ErrNotExist) {
			if errors.Is(terr, errAssetSymlink) || errors.Is(terr, errAssetBadComponent) {
				return "", false, false, fmt.Errorf("%s 目标路径含 symlink/非目录组件（拒绝复用/写入）：%s（%w）", kind, dstDisplay, terr)
			}
			return "", false, false, fmt.Errorf("检查目标资产 %s：%w", dstDisplay, terr)
		}
		dirRel := fullRel
		if idx := strings.LastIndex(fullRel, "/"); idx >= 0 {
			dirRel = fullRel[:idx]
		}
		if err := ensureRootDirNoSymlink(targetRoot, dirRel); err != nil {
			return "", false, false, fmt.Errorf("%s 创建目标目录失败（%w）：%s", kind, err, dstDisplay)
		}
		tmpRel := fullRel + ".etl-copy-tmp"
		_ = targetRoot.Remove(tmpRel)
		srcF, err := srcRoot.Open(relSlash)
		if err != nil {
			return "", false, false, fmt.Errorf("打开源资产 %s：%w", srcDisplay, err)
		}
		dstF, err := targetRoot.OpenFile(tmpRel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = srcF.Close()
			return "", false, false, fmt.Errorf("创建目标资产临时文件 %s：%w", dstDisplay+".etl-copy-tmp", err)
		}
		_, copyErr := io.Copy(dstF, srcF)
		closeErr := dstF.Close()
		_ = srcF.Close()
		if copyErr == nil && closeErr != nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			_ = targetRoot.Remove(tmpRel)
			return "", false, false, fmt.Errorf("复制资产 %s → %s：%w", srcDisplay, dstDisplay, copyErr)
		}
		tinfo, statErr := targetRoot.Lstat(tmpRel)
		if statErr != nil {
			_ = targetRoot.Remove(tmpRel)
			return "", false, false, fmt.Errorf("校验临时资产 %s：%w", dstDisplay+".etl-copy-tmp", statErr)
		}
		if tinfo.Mode()&os.ModeSymlink != 0 || !tinfo.Mode().IsRegular() {
			_ = targetRoot.Remove(tmpRel)
			return "", false, false, fmt.Errorf("临时资产不是普通文件：%s", dstDisplay+".etl-copy-tmp")
		}
		tmpSHA, shaErr := fileSHA256FromRoot(targetRoot, tmpRel)
		if shaErr != nil || tinfo.Size() != actualSize || tmpSHA != srcSHA {
			_ = targetRoot.Remove(tmpRel)
			if shaErr != nil {
				return "", false, false, fmt.Errorf("校验临时资产 sha256：%w", shaErr)
			}
			return "", false, false, fmt.Errorf("复制后校验失败 %s：期望 size=%d sha=%s，实际 size=%d sha=%s",
				dstDisplay, actualSize, srcSHA, tinfo.Size(), tmpSHA)
		}
		if err := targetRoot.Rename(tmpRel, fullRel); err != nil {
			_ = targetRoot.Remove(tmpRel)
			return "", false, false, fmt.Errorf("落盘目标资产 %s：%w", dstDisplay, err)
		}
		rep.FilesCopied++
		rep.BytesCopied += actualSize
		if kind == "attachments" {
			attCopied[relSlash] = true
		} else {
			bkpCopied[relSlash] = true
		}
		return dstDisplay, needsRewrite && !alreadyTarget, false, nil
	}

	// 1) attachment_files（storage_path，绝对路径在源根下则改写）。
	arows, err := db.QueryContext(ctx, `SELECT id, storage_path, sha256, size_bytes FROM attachment_files ORDER BY id`)
	if err != nil {
		return rep, fmt.Errorf("读取 attachment_files：%w", err)
	}
	type attRow struct {
		id, path, sha string
		size          int64
		hasSize       bool
	}
	var atts []attRow
	for arows.Next() {
		var id string
		var path, sha sql.NullString
		var size sql.NullInt64
		if err := arows.Scan(&id, &path, &sha, &size); err != nil {
			_ = arows.Close()
			return rep, err
		}
		if !path.Valid || strings.TrimSpace(path.String) == "" {
			_ = arows.Close()
			return rep, fmt.Errorf("attachment_files id=%s 的 storage_path 为空", id)
		}
		if !size.Valid {
			_ = arows.Close()
			return rep, fmt.Errorf("attachment_files id=%s 缺少 size_bytes", id)
		}
		atts = append(atts, attRow{id: id, path: path.String, sha: sha.String, size: size.Int64, hasSize: true})
	}
	if err := arows.Err(); err != nil {
		_ = arows.Close()
		return rep, err
	}
	_ = arows.Close()
	for _, a := range atts {
		dstPath, rewrite, _, err := copyOne(layout.SourceAttachmentDir, srcAttachRoot, layout.TargetAttachmentDir, "attachments", a.path, "attachments", a.sha, a.size, a.hasSize)
		if err != nil {
			return rep, err
		}
		if rewrite {
			pending = append(pending, pendingAssetRewrite{
				table: "attachment_files", column: "storage_path", rowKey: a.id,
				where: "id = ?", whereArgs: []any{a.id}, oldPath: a.path, newPath: dstPath,
			})
		}
	}

	// 2) backup_artifacts（storage_path 指向备份根）。
	brows, err := db.QueryContext(ctx, `SELECT id, storage_path, checksum_sha256, size_bytes FROM backup_artifacts ORDER BY id`)
	if err != nil {
		return rep, fmt.Errorf("读取 backup_artifacts：%w", err)
	}
	type bkpRow struct {
		id, path, sha string
		size          int64
		hasSize       bool
	}
	var bkps []bkpRow
	for brows.Next() {
		var id string
		var path, sha sql.NullString
		var size sql.NullInt64
		if err := brows.Scan(&id, &path, &sha, &size); err != nil {
			_ = brows.Close()
			return rep, err
		}
		if !path.Valid || strings.TrimSpace(path.String) == "" {
			_ = brows.Close()
			return rep, fmt.Errorf("backup_artifacts id=%s 的 storage_path 为空", id)
		}
		bkps = append(bkps, bkpRow{id: id, path: path.String, sha: sha.String, size: size.Int64, hasSize: size.Valid})
	}
	if err := brows.Err(); err != nil {
		_ = brows.Close()
		return rep, err
	}
	_ = brows.Close()
	for _, b := range bkps {
		dstPath, rewrite, _, err := copyOne(layout.SourceBackupDir, srcBackupRoot, layout.TargetBackupDir, "backups", b.path, "backups", b.sha, b.size, b.hasSize)
		if err != nil {
			return rep, err
		}
		if rewrite {
			pending = append(pending, pendingAssetRewrite{
				table: "backup_artifacts", column: "storage_path", rowKey: b.id,
				where: "id = ?", whereArgs: []any{b.id}, oldPath: b.path, newPath: dstPath,
			})
		}
	}

	// 3) 头像：profile-avatars/<user_id>/<avatar_file_id>。
	prows, err := db.QueryContext(ctx, `SELECT user_id, avatar_file_id FROM user_profiles
		WHERE avatar_file_id IS NOT NULL AND TRIM(avatar_file_id) <> '' ORDER BY user_id`)
	if err != nil {
		return rep, fmt.Errorf("读取 user_profiles 头像：%w", err)
	}
	type avatarRow struct{ userID, avatarID string }
	var avatars []avatarRow
	for prows.Next() {
		var userID, avatarID string
		if err := prows.Scan(&userID, &avatarID); err != nil {
			_ = prows.Close()
			return rep, err
		}
		if !safePathSegment(userID) || !safePathSegment(avatarID) {
			_ = prows.Close()
			return rep, fmt.Errorf("头像路径非法：user_id=%q avatar_file_id=%q", userID, avatarID)
		}
		avatars = append(avatars, avatarRow{userID, avatarID})
	}
	if err := prows.Err(); err != nil {
		_ = prows.Close()
		return rep, err
	}
	_ = prows.Close()
	for _, av := range avatars {
		rel := filepath.Join("profile-avatars", av.userID, av.avatarID)
		if _, _, _, err := copyOne(layout.SourceAttachmentDir, srcAttachRoot, layout.TargetAttachmentDir, "attachments", rel, "attachments", "", 0, false); err != nil {
			return rep, err
		}
	}

	// 4) 分类自定义图标（custom_icon_path，绝对路径在源根下则改写）。
	crows, err := db.QueryContext(ctx, `SELECT user_id, sync_id, custom_icon_path FROM user_category_projection
		WHERE custom_icon_path IS NOT NULL AND TRIM(custom_icon_path) <> '' ORDER BY user_id, sync_id`)
	if err != nil {
		return rep, fmt.Errorf("读取类别自定义图标：%w", err)
	}
	type iconRow struct{ userID, syncID, path string }
	var icons []iconRow
	for crows.Next() {
		var userID, syncID string
		var path sql.NullString
		if err := crows.Scan(&userID, &syncID, &path); err != nil {
			_ = crows.Close()
			return rep, err
		}
		icons = append(icons, iconRow{userID, syncID, path.String})
	}
	if err := crows.Err(); err != nil {
		_ = crows.Close()
		return rep, err
	}
	_ = crows.Close()
	for _, ic := range icons {
		dstPath, rewrite, _, err := copyOne(layout.SourceAttachmentDir, srcAttachRoot, layout.TargetAttachmentDir, "attachments", ic.path, "attachments", "", 0, false)
		if err != nil {
			return rep, err
		}
		if rewrite {
			pending = append(pending, pendingAssetRewrite{
				table: "user_category_projection", column: "custom_icon_path", rowKey: ic.userID + "/" + ic.syncID,
				where: "user_id = ? AND sync_id = ?", whereArgs: []any{ic.userID, ic.syncID},
				oldPath: ic.path, newPath: dstPath,
			})
		}
	}

	// 5) 应用路径改写（单事务；失败回滚，临时库不发布）。
	if len(pending) > 0 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return rep, err
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		for _, pw := range pending {
			if pw.oldPath == pw.newPath {
				continue
			}
			q := `UPDATE ` + quoteIdent(pw.table) + ` SET ` + quoteIdent(pw.column) + ` = ? WHERE ` + pw.where
			args := append([]any{pw.newPath}, pw.whereArgs...)
			res, err := tx.ExecContext(ctx, q, args...)
			if err != nil {
				return rep, fmt.Errorf("改写 %s.%s 路径：%w", pw.table, pw.column, err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return rep, fmt.Errorf("改写 %s.%s 路径影响 %d 行（期望 1）", pw.table, pw.column, n)
			}
			rep.Rewrites = append(rep.Rewrites, AssetPathRewrite{
				Table: pw.table, Row: pw.rowKey, Column: pw.column, Old: pw.oldPath, New: pw.newPath,
			})
		}
		if err := tx.Commit(); err != nil {
			return rep, fmt.Errorf("提交资产路径改写：%w", err)
		}
		committed = true
	}

	// 6) 未引用文件清单（未复制，源保留）。
	collectUnmigrated := func(root, kind string, copied map[string]bool) {
		if root == "" {
			return
		}
		var items []UnmigratedAsset
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(root, p)
			if rerr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if copied[relSlash] {
				return nil
			}
			reason := "源目录中未被 DB 引用（未复制，源文件保留）"
			if info.Mode()&os.ModeSymlink != 0 {
				reason = "symlink（未复制，源文件保留）"
			}
			items = append(items, UnmigratedAsset{Kind: kind, Path: relSlash, Reason: reason})
			return nil
		})
		sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
		rep.Unmigrated = append(rep.Unmigrated, items...)
	}
	collectUnmigrated(layout.SourceAttachmentDir, "attachments", attCopied)
	collectUnmigrated(layout.SourceBackupDir, "backups", bkpCopied)
	if len(rep.Unmigrated) > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%d 个源文件未被 DB 引用，未复制（保留在源目录，已列入 unmigrated）", len(rep.Unmigrated)))
	}
	return rep, nil
}

func relWithinRoot(root, p string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

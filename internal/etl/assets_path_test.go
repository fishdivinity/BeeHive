package etl

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func snapshotTreeNoFollow(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		info, lerr := os.Lstat(p)
		if lerr != nil {
			return lerr
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, rerr := os.Readlink(p)
			if rerr != nil {
				return rerr
			}
			out[rel] = "symlink:" + target
		case info.IsDir():
			out[rel] = "dir"
		default:
			out[rel] = "file:" + mustSHA(t, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return out
}

func requireSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported on this platform/session: %v", err)
	}
}

func TestCopyAssetsRejectsTargetRootSymlinkToSource(t *testing.T) {
	ctx := context.Background()
	root, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
	before := snapshotTreeNoFollow(t, root)
	work := t.TempDir()
	to := filepath.Join(work, "go.db")
	evil := filepath.Join(work, "evil-target")
	requireSymlink(t, srcAssets, evil)
	res, err := Run(ctx, Options{
		From: srcDB, To: to, Verify: true, CopyAssets: true,
		AttachmentDir: srcAssets, BackupDir: srcBackups,
		TargetAssetRoot: evil, BackupOut: filepath.Join(work, "bak.db"),
	})
	if err == nil || res == nil || res.OK {
		t.Fatalf("target root symlink -> source root must fail: err=%v res=%+v", err, res)
	}
	if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
		t.Fatalf("target db must not be published on symlink rejection")
	}
	if after := snapshotTreeNoFollow(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("source tree changed after rejected symlink target root")
	}
	for _, name := range []string{"attachments", "backups"} {
		if _, statErr := os.Stat(filepath.Join(srcAssets, name)); !os.IsNotExist(statErr) {
			t.Fatalf("source tree gained %s/ through symlink target root", name)
		}
	}
}

func TestCopyAssetsRejectsTargetIntermediateSymlinks(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		rel      string
		external string
	}{
		{"icons", filepath.Join("attachments", "icons"), "external-icons"},
		{"ledger_a", filepath.Join("attachments", "ledger-a"), "external-ledger-a"},
		{"profile_avatars", filepath.Join("attachments", "profile-avatars", "u1"), "external-avatars-u1"},
		{"backups", filepath.Join("backups", "backup-assets"), "external-backup-assets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
			before := snapshotTreeNoFollow(t, root)
			work := t.TempDir()
			to := filepath.Join(work, "go.db")
			targetRoot := filepath.Join(work, "target")
			linkPath := filepath.Join(targetRoot, tc.rel)
			if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
				t.Fatal(err)
			}
			extDir := filepath.Join(work, tc.external)
			if err := os.MkdirAll(extDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// 外部目录放一个与源同内容的诱饵（即使内容匹配也不能经 symlink 写入/复用）。
			if tc.name == "icons" {
				if err := os.WriteFile(filepath.Join(extDir, "cat-1.png"), []byte("icon-bytes"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			extBefore := snapshotTreeNoFollow(t, extDir)
			requireSymlink(t, extDir, linkPath)
			res, err := Run(ctx, Options{
				From: srcDB, To: to, Verify: true, CopyAssets: true,
				AttachmentDir: srcAssets, BackupDir: srcBackups,
				TargetAssetRoot: targetRoot, BackupOut: filepath.Join(work, "bak.db"),
			})
			if err == nil || res == nil || res.OK {
				t.Fatalf("target intermediate symlink %s should fail: err=%v res=%+v", tc.rel, err, res)
			}
			if !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("error should mention symlink: %v", err)
			}
			if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
				t.Fatalf("target db must not be published")
			}
			if after := snapshotTreeNoFollow(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("source tree changed")
			}
			if after := snapshotTreeNoFollow(t, extDir); !reflect.DeepEqual(extBefore, after) {
				t.Fatalf("external symlink target dir changed: before=%v after=%v", extBefore, after)
			}
		})
	}
}

func TestCopyAssetsResumeAfterRemovingTargetSymlink(t *testing.T) {
	ctx := context.Background()
	root, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
	before := snapshotTreeNoFollow(t, root)
	work := t.TempDir()
	to := filepath.Join(work, "go.db")
	targetRoot := filepath.Join(work, "target")
	linkPath := filepath.Join(targetRoot, "attachments", "icons")
	extDir := filepath.Join(work, "external-icons")
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	requireSymlink(t, extDir, linkPath)
	opts := Options{
		From: srcDB, To: to, Verify: true, CopyAssets: true,
		AttachmentDir: srcAssets, BackupDir: srcBackups,
		TargetAssetRoot: targetRoot, BackupOut: filepath.Join(work, "bak.db"),
	}
	res, err := Run(ctx, opts)
	if err == nil || res == nil || res.OK {
		t.Fatalf("symlink target dir should fail: err=%v res=%+v", err, res)
	}
	if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
		t.Fatalf("target db must not be published")
	}
	// 安全路径上先复制的文件保留；移除 symlink 后用 --resume 幂等复用并成功。
	if _, err := os.Stat(filepath.Join(targetRoot, "attachments", "ledger-a", "att-1.png")); err != nil {
		t.Fatalf("safe previously copied asset missing: %v", err)
	}
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkPath, 0o755); err != nil {
		t.Fatal(err)
	}
	opts.Resume = true
	res, err = Run(ctx, opts)
	if err != nil || res == nil || !res.OK || !res.Resumed || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("resume after fixing target symlink failed: err=%v res=%+v", err, res)
	}
	if res.Assets == nil || res.Assets.FilesReused == 0 {
		t.Fatalf("expected idempotent reuse of previously copied safe asset: %+v", res.Assets)
	}
	if after := snapshotTreeNoFollow(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("source tree changed")
	}
}

func TestCopyAssetsRejectsSourceIntermediateSymlink(t *testing.T) {
	ctx := context.Background()
	root, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
	work := t.TempDir()
	extLedger := filepath.Join(work, "external-ledger-a")
	realLedger := filepath.Join(srcAssets, "ledger-a")
	if err := os.Rename(realLedger, extLedger); err != nil {
		t.Fatal(err)
	}
	requireSymlink(t, extLedger, realLedger)
	before := snapshotTreeNoFollow(t, root)
	extBefore := snapshotTreeNoFollow(t, extLedger)
	to := filepath.Join(work, "go.db")
	targetRoot := filepath.Join(work, "target")
	res, err := Run(ctx, Options{
		From: srcDB, To: to, Verify: true, CopyAssets: true,
		AttachmentDir: srcAssets, BackupDir: srcBackups,
		TargetAssetRoot: targetRoot, BackupOut: filepath.Join(work, "bak.db"),
	})
	if err == nil || res == nil || res.OK {
		t.Fatalf("source intermediate symlink should fail copy-assets: err=%v res=%+v", err, res)
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error should mention symlink: %v", err)
	}
	if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
		t.Fatalf("target db must not be published")
	}
	if after := snapshotTreeNoFollow(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("source tree changed")
	}
	if after := snapshotTreeNoFollow(t, extLedger); !reflect.DeepEqual(extBefore, after) {
		t.Fatalf("external source symlink target changed")
	}
	if _, statErr := os.Stat(filepath.Join(targetRoot, "attachments", "ledger-a", "att-1.png")); !os.IsNotExist(statErr) {
		t.Fatalf("external source content must not be copied through symlink")
	}

	// 同一 symlink 源根下 --verify 必须失败并定位 assets.attachments。
	srcPath, goPath, _, _ := migrateBase(t)
	rep, verr := Verify(ctx, srcPath, goPath, VerifyOptions{AttachmentDir: srcAssets, BackupDir: srcBackups})
	if verr != nil || rep == nil || rep.OK {
		t.Fatalf("verify with source intermediate symlink should fail: err=%v ok=%v", verr, rep != nil && rep.OK)
	}
	e := requireRepError(t, rep, "assets.attachments")
	if !strings.Contains(e, "symlink=") || strings.Contains(e, "symlink=0") {
		t.Fatalf("verify should count symlink component failure: %s", e)
	}
	if after := snapshotTreeNoFollow(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("source tree changed by verify")
	}
}

func TestVerifyRejectsIntermediateSymlinks(t *testing.T) {
	ctx := context.Background()
	srcPath, goPath, fixtureAssets, fixtureBackups := migrateBase(t)
	_ = ctx
	for _, tc := range []struct {
		name        string
		rel         string
		externalRel string
		copyFrom    string
		wantChecks  []string
	}{
		{
			"icons_dir", "icons", "ext-icons", "icons",
			[]string{"assets.attachments", "assets.category_custom_icons"},
		},
		{
			"ledger_a_dir", "ledger-a", "ext-ledger", "ledger-a",
			[]string{"assets.attachments"},
		},
		{
			"avatar_user_dir", filepath.Join("profile-avatars", "u1"), "ext-avatar", filepath.Join("profile-avatars", "u1"),
			[]string{"assets.profile_avatars"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ad := filepath.Join(dir, "assets")
			bd := filepath.Join(dir, "backups")
			copyDir(t, fixtureAssets, ad)
			copyDir(t, fixtureBackups, bd)
			ext := filepath.Join(dir, tc.externalRel)
			srcRel := filepath.Join(ad, tc.rel)
			if err := os.Rename(srcRel, ext); err != nil {
				t.Fatal(err)
			}
			requireSymlink(t, ext, srcRel)
			before := snapshotTreeNoFollow(t, dir)
			rep, verr := Verify(ctx, srcPath, goPath, VerifyOptions{AttachmentDir: ad, BackupDir: bd})
			if verr != nil || rep == nil || rep.OK {
				t.Fatalf("verify with intermediate symlink should fail: err=%v ok=%v", verr, rep != nil && rep.OK)
			}
			for _, want := range tc.wantChecks {
				e := requireRepError(t, rep, want)
				if !strings.Contains(e, "symlink=") {
					t.Fatalf("%s should report symlink: %s", want, e)
				}
			}
			// 显式 --allow-unchecked-assets 不得放过 symlink 越界。
			rep2, verr2 := Verify(ctx, srcPath, goPath, VerifyOptions{
				AttachmentDir: ad, BackupDir: bd, AllowUncheckedAssets: true,
			})
			if verr2 != nil || rep2 == nil || rep2.OK {
				t.Fatalf("allow-unchecked must not bypass symlink failure: err=%v ok=%v", verr2, rep2 != nil && rep2.OK)
			}
			if after := snapshotTreeNoFollow(t, dir); !reflect.DeepEqual(before, after) {
				t.Fatalf("verify modified asset tree")
			}
		})
	}
}

func TestVerifyRejectsAbsolutePathOutsideRoot(t *testing.T) {
	ctx := context.Background()
	srcPath, goPath, fixtureAssets, fixtureBackups := migrateBase(t)
	root, _, srcAssets, _ := prepareCopySource(t, false)
	// 构造根外绝对路径（存在且内容与 DB 记录相同），带资产根 verify 仍必须拒绝。
	outside := filepath.Join(root, "outside-att-1.png")
	if err := os.WriteFile(outside, mustRead(t, filepath.Join(fixtureAssets, "ledger-a", "att-1.png")), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = srcAssets
	bad := tamperedCopy(t, goPath, `UPDATE attachment_files SET storage_path='`+strings.ReplaceAll(outside, `'`, `''`)+`' WHERE id='att-1'`)
	rep, verr := Verify(ctx, srcPath, bad, VerifyOptions{AttachmentDir: fixtureAssets, BackupDir: fixtureBackups})
	if verr != nil || rep == nil || rep.OK {
		t.Fatalf("absolute path outside asset root should fail: err=%v ok=%v", verr, rep != nil && rep.OK)
	}
	e := requireRepError(t, rep, "assets.attachments")
	if !strings.Contains(e, "bad_path=1") || !strings.Contains(e, "不在资产根内") {
		t.Fatalf("expected bad_path outside-root failure: %s", e)
	}
}

func TestVerifyResolvesSymlinkRootSafely(t *testing.T) {
	ctx := context.Background()
	srcPath, goPath, fixtureAssets, fixtureBackups := migrateBase(t)
	work := t.TempDir()
	link := filepath.Join(work, "assets-link")
	requireSymlink(t, fixtureAssets, link)
	rep, verr := Verify(ctx, srcPath, goPath, VerifyOptions{AttachmentDir: link, BackupDir: fixtureBackups})
	if verr != nil || rep == nil || !rep.OK {
		t.Fatalf("root-level symlink should resolve to real root and pass: err=%v errors=%v", verr, rep.Errors)
	}
}

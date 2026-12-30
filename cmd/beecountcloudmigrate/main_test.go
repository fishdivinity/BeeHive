package main

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/etl"
)

func fixture(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "internal", "etl", "testdata", "python_head.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	return p
}

func TestRunMigrateVerifyAndReport(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "go.db")
	report := filepath.Join(dir, "report.json")
	backup := filepath.Join(dir, "backup.db")
	code := run([]string{
		"--from", fixture(t), "--to", to, "--verify", "--quiet",
		"--backup-out", backup, "--report", report,
		"--attachment-dir", filepath.Join("..", "..", "internal", "etl", "testdata", "assets"),
		"--backup-dir", filepath.Join("..", "..", "internal", "etl", "testdata", "backups"),
	})
	if code != 0 {
		t.Fatalf("migrate exit code = %d", code)
	}
	var res etl.Result
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Mode != "migrate" || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("report not ok: %+v", res)
	}
	// 已有目标 + --verify：只读校验模式。
	if code := run([]string{
		"--from", fixture(t), "--to", to, "--verify", "--quiet",
		"--attachment-dir", filepath.Join("..", "..", "internal", "etl", "testdata", "assets"),
		"--backup-dir", filepath.Join("..", "..", "internal", "etl", "testdata", "backups"),
	}); code != 0 {
		t.Fatalf("verify-only exit code = %d", code)
	}
	// 已有目标不带 --verify：失败且非 0。
	if code := run([]string{"--from", fixture(t), "--to", to, "--quiet"}); code == 0 {
		t.Fatal("existing target without verify should fail")
	}
	// 缺 --from/--to：失败。
	if code := run([]string{"--quiet"}); code == 0 {
		t.Fatal("missing args should fail")
	}
}

func TestRunReverseExportCLI(t *testing.T) {
	dir := t.TempDir()
	goDB := filepath.Join(dir, "go.db")
	if code := run([]string{"--from", fixture(t), "--to", goDB, "--quiet", "--backup-out", filepath.Join(dir, "b.db")}); code != 0 {
		t.Fatalf("migrate exit code = %d", code)
	}
	pyDB := filepath.Join(dir, "reverse.db")
	report := filepath.Join(dir, "reverse-report.json")
	if code := run([]string{
		"--reverse-export", "--from", goDB, "--to", pyDB, "--verify", "--quiet", "--report", report,
		"--attachment-dir", filepath.Join("..", "..", "internal", "etl", "testdata", "assets"),
		"--backup-dir", filepath.Join("..", "..", "internal", "etl", "testdata", "backups"),
	}); code != 0 {
		t.Fatalf("reverse export exit code = %d", code)
	}
	if _, err := os.Stat(pyDB + ".loss.json"); err != nil {
		t.Fatalf("loss report missing: %v", err)
	}
	var res etl.Result
	raw, _ := os.ReadFile(report)
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Mode != "reverse-export" || res.LossReport == nil || len(res.LossReport.Items) == 0 {
		t.Fatalf("reverse report not ok: %+v", res)
	}
}

func TestCLIVerifyUncheckedFailClosedAndOptIn(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "go.db")
	assets := filepath.Join("..", "..", "internal", "etl", "testdata", "assets")
	backups := filepath.Join("..", "..", "internal", "etl", "testdata", "backups")
	if code := run([]string{
		"--from", fixture(t), "--to", to, "--verify", "--quiet",
		"--backup-out", filepath.Join(dir, "bak.db"),
		"--attachment-dir", assets, "--backup-dir", backups,
	}); code != 0 {
		t.Fatalf("migrate exit code = %d", code)
	}
	// 已有目标 verify 不传资产目录：默认 fail-closed。
	if code := run([]string{"--from", fixture(t), "--to", to, "--verify", "--quiet"}); code == 0 {
		t.Fatal("verify without asset dirs must fail closed")
	}
	// 显式 opt-in 允许 unchecked：成功且报告 notes 记录风险。
	report := filepath.Join(dir, "verify.json")
	if code := run([]string{
		"--from", fixture(t), "--to", to, "--verify", "--quiet",
		"--allow-unchecked-assets", "--report", report,
	}); code != 0 {
		t.Fatalf("verify --allow-unchecked-assets exit code = %d", code)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var res etl.Result
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("verify allow-unchecked report not ok: %+v", res.Verify)
	}
	found := false
	for _, n := range res.Verify.Notes {
		if strings.Contains(n, "allow-unchecked-assets") {
			found = true
		}
	}
	if !found {
		t.Fatalf("verify notes missing allow-unchecked warning: %v", res.Verify.Notes)
	}
}

func TestCLICopyAssetsFlagAndRejectReverse(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "go.db")
	targetRoot := filepath.Join(dir, "assets-out")
	report := filepath.Join(dir, "migrate.json")
	assets := filepath.Join("..", "..", "internal", "etl", "testdata", "assets")
	backups := filepath.Join("..", "..", "internal", "etl", "testdata", "backups")
	code := run([]string{
		"--from", fixture(t), "--to", to, "--verify", "--quiet",
		"--copy-assets", "--target-asset-root", targetRoot,
		"--attachment-dir", assets, "--backup-dir", backups,
		"--backup-out", filepath.Join(dir, "bak.db"), "--report", report,
	})
	if code != 0 {
		t.Fatalf("migrate --copy-assets exit code = %d", code)
	}
	raw, _ := os.ReadFile(report)
	var res etl.Result
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Assets == nil || !res.Assets.Enabled || res.Assets.FilesCopied != 5 {
		t.Fatalf("copy-assets report: %+v", res.Assets)
	}
	for _, rel := range []string{
		filepath.Join("attachments", "ledger-a", "att-1.png"),
		filepath.Join("attachments", "profile-avatars", "u1", "avatar-u1.png"),
		filepath.Join("attachments", "icons", "cat-custom.png"),
		filepath.Join("backups", "backup-assets", "b.zip"),
	} {
		if st, err := os.Stat(filepath.Join(targetRoot, rel)); err != nil || st.Size() == 0 {
			t.Fatalf("copied asset %s missing: %v", rel, err)
		}
	}
	// 已有目标 + --verify --copy-assets：按目标根只读校验，通过。
	if code := run([]string{
		"--from", fixture(t), "--to", to, "--verify", "--quiet",
		"--copy-assets", "--target-asset-root", targetRoot,
		"--attachment-dir", assets, "--backup-dir", backups,
	}); code != 0 {
		t.Fatalf("verify-only --copy-assets exit code = %d", code)
	}
	// 反向导出不接受 --copy-assets（避免误导）。
	if code := run([]string{
		"--reverse-export", "--from", to, "--to", filepath.Join(dir, "rev.db"),
		"--copy-assets", "--quiet",
	}); code != 2 {
		t.Fatalf("reverse-export --copy-assets exit code = %d want 2", code)
	}
}

func copyTreeForCLI(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	})
	if err != nil {
		t.Fatalf("copy tree %s -> %s: %v", src, dst, err)
	}
}

func treeSignatureForCLI(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		h.Write([]byte(filepath.ToSlash(rel)))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
		return nil
	})
	if err != nil {
		t.Fatalf("tree signature %s: %v", root, err)
	}
	return string(h.Sum(nil))
}

func TestCLICopyAssetsSymlinkNegativeAndSafePositive(t *testing.T) {
	dir := t.TempDir()
	fixtureAssets := filepath.Join("..", "..", "internal", "etl", "testdata", "assets")
	fixtureBackups := filepath.Join("..", "..", "internal", "etl", "testdata", "backups")
	symsrc := filepath.Join(dir, "symsrc")
	backups := filepath.Join(dir, "backups")
	copyTreeForCLI(t, fixtureAssets, symsrc)
	copyTreeForCLI(t, fixtureBackups, backups)
	before := treeSignatureForCLI(t, symsrc)
	evilTarget := filepath.Join(dir, "evil-target")
	if err := os.Symlink(symsrc, evilTarget); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	toBad := filepath.Join(dir, "bad.db")
	badReport := filepath.Join(dir, "bad.json")
	code := run([]string{
		"--from", fixture(t), "--to", toBad, "--copy-assets",
		"--target-asset-root", evilTarget, "--verify",
		"--attachment-dir", symsrc, "--backup-dir", backups,
		"--backup-out", filepath.Join(dir, "bad-bak.db"), "--report", badReport, "--quiet",
	})
	if code != 1 {
		t.Fatalf("CLI target-root symlink -> source should exit 1, got %d", code)
	}
	if _, err := os.Stat(toBad); !os.IsNotExist(err) {
		t.Fatalf("bad.db must not be published on symlink rejection")
	}
	for _, name := range []string{"attachments", "backups"} {
		if _, err := os.Stat(filepath.Join(symsrc, name)); !os.IsNotExist(err) {
			t.Fatalf("symsrc unexpectedly gained %s/", name)
		}
	}
	if after := treeSignatureForCLI(t, symsrc); after != before {
		t.Fatalf("source asset tree changed after CLI symlink rejection")
	}
	if raw, err := os.ReadFile(badReport); err != nil {
		t.Fatalf("report should be written on failure: %v", err)
	} else {
		var res etl.Result
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if res.OK {
			t.Fatalf("failure report must have ok=false: %+v", res)
		}
	}
	// 安全目标根正例：exit 0、verify 通过、源树不变。
	safeTarget := filepath.Join(dir, "safe-target")
	toGood := filepath.Join(dir, "good.db")
	goodReport := filepath.Join(dir, "good.json")
	code = run([]string{
		"--from", fixture(t), "--to", toGood, "--copy-assets",
		"--target-asset-root", safeTarget, "--verify",
		"--attachment-dir", symsrc, "--backup-dir", backups,
		"--backup-out", filepath.Join(dir, "good-bak.db"), "--report", goodReport, "--quiet",
	})
	if code != 0 {
		t.Fatalf("safe --copy-assets CLI exit code = %d", code)
	}
	if raw, err := os.ReadFile(goodReport); err != nil {
		t.Fatal(err)
	} else {
		var res etl.Result
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if !res.OK || res.Verify == nil || !res.Verify.OK || res.Assets == nil {
			t.Fatalf("safe copy-assets report not ok: %+v", res)
		}
	}
	if after := treeSignatureForCLI(t, symsrc); after != before {
		t.Fatalf("source asset tree changed after safe copy-assets")
	}
	// CLI --verify 中间目录 symlink：即使末级内容/sha 匹配也必须失败。
	ledgerDir := filepath.Join(safeTarget, "attachments", "ledger-a")
	extLedger := filepath.Join(dir, "ext-ledger-a")
	if err := os.Rename(ledgerDir, extLedger); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extLedger, ledgerDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	code = run([]string{
		"--from", fixture(t), "--to", toGood, "--verify", "--quiet",
		"--attachment-dir", filepath.Join(safeTarget, "attachments"),
		"--backup-dir", filepath.Join(safeTarget, "backups"),
	})
	if code != 1 {
		t.Fatalf("CLI verify with intermediate symlink should exit 1, got %d", code)
	}
}

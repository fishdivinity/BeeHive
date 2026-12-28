package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/store"
)

type fakeCopyCall struct {
	Src string
	Dst string
}

type fakeRclone struct {
	mu        sync.Mutex
	rewrites  int
	readErr   error
	confText  string
	revealMap map[string]string
	testOK    bool
	testErr   *string
	listing   []string
	lsItems   map[string][]map[string]any
	lsErr     error
	objects   map[string][]byte
	copies    []fakeCopyCall
	deleted   []string
	copyFn    func(src, dst string, onProgress func(Progress)) (int, string)
	rewriteFn func(ctx context.Context, st *store.Store, userID string) error
}

func newFakeRclone() *fakeRclone {
	return &fakeRclone{testOK: true, objects: map[string][]byte{}, revealMap: map[string]string{}}
}

func (f *fakeRclone) RewriteFromDB(ctx context.Context, st *store.Store, userID string) error {
	f.mu.Lock()
	fn := f.rewriteFn
	f.rewrites++
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, st, userID)
	}
	return nil
}

func (f *fakeRclone) ReadText() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.confText, f.readErr
}

func (f *fakeRclone) RevealPassword(obscured string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revealMap[obscured]
}

func (f *fakeRclone) TestPath(path string) (bool, *string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.testOK {
		return false, f.testErr, nil
	}
	listing := f.listing
	if listing == nil {
		listing = []string{}
	}
	return true, nil, listing
}

func (f *fakeRclone) CopyTo(ctx context.Context, src, dst string, onProgress func(Progress), timeout time.Duration) (int, string) {
	f.mu.Lock()
	f.copies = append(f.copies, fakeCopyCall{Src: src, Dst: dst})
	fn := f.copyFn
	f.mu.Unlock()
	if fn != nil {
		return fn(src, dst, onProgress)
	}
	// 默认行为：source 是本地文件 → 上传到内存 objects；source 是已有 object key → 下载写本地。
	f.mu.Lock()
	data, isDownload := f.objects[src]
	f.mu.Unlock()
	if isDownload {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return 1, err.Error()
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return 1, err.Error()
		}
		if onProgress != nil {
			onProgress(Progress{BytesTransferred: int64(len(data)), BytesTotal: int64(len(data)), Speed: 1.5})
			onProgress(Progress{BytesTransferred: int64(len(data)), BytesTotal: int64(len(data)), Speed: 2.5, ETASeconds: new(int64(0))})
		}
		return 0, "downloaded"
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return 1, "read src failed: " + err.Error()
	}
	f.mu.Lock()
	f.objects[dst] = data
	f.mu.Unlock()
	if onProgress != nil {
		onProgress(Progress{BytesTransferred: int64(len(data)), BytesTotal: int64(len(data)), Speed: 3.5})
	}
	return 0, "uploaded"
}

func (f *fakeRclone) LsJSON(ctx context.Context, remote string, maxDepth int) ([]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lsErr != nil {
		return nil, f.lsErr
	}
	if items, ok := f.lsItems[remote]; ok {
		return items, nil
	}
	return []map[string]any{}, nil
}

func (f *fakeRclone) DeleteFile(ctx context.Context, remotePath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, remotePath)
	delete(f.objects, remotePath)
	return nil
}

//go:fix inline
func ptrInt64(v int64) *int64 { return new(v) }

type recordNotifier struct {
	mu     sync.Mutex
	events []map[string]any
	byUser map[string][]map[string]any
}

func (n *recordNotifier) BroadcastToUser(userID string, payload map[string]any) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.events == nil {
		n.events = []map[string]any{}
	}
	n.events = append(n.events, payload)
	if n.byUser == nil {
		n.byUser = map[string][]map[string]any{}
	}
	n.byUser[userID] = append(n.byUser[userID], payload)
	return nil
}

func (n *recordNotifier) snapshot() []map[string]any {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]map[string]any, len(n.events))
	copy(out, n.events)
	return out
}

type backupTestEnv struct {
	t    *testing.T
	svc  *Service
	st   *store.Store
	cfg  *config.Config
	fake *fakeRclone
	hub  *recordNotifier
	root string
	now  time.Time
}

func newBackupTestEnv(t *testing.T) *backupTestEnv {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		AppName:                   "BeeCount Cloud",
		AppEnv:                    "test",
		JWTSecret:                 "test-secret-at-least-32-bytes-long!!",
		BackupStorageDir:          filepath.Join(root, "backups"),
		BackupStagingDir:          filepath.Join(root, "backup-staging"),
		RestoreDir:                filepath.Join(root, "restore"),
		AttachmentStorageDir:      filepath.Join(root, "attachments"),
		RcloneConfigPath:          filepath.Join(root, "rclone.conf"),
		RcloneBinary:              "rclone",
		BackupSchedulerEnabled:    false,
		SchedulerTimezone:         "UTC",
		BackupMaxUploadBytes:      1 << 20,
		DeviceOnlineWindowMinutes: 10,
	}
	if err := os.MkdirAll(cfg.AttachmentStorageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(root, "backup.db"))
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fake := newFakeRclone()
	hub := &recordNotifier{}
	env := &backupTestEnv{t: t, st: st, cfg: cfg, fake: fake, hub: hub, root: root,
		now: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)}
	svc, err := New(st, cfg, WithNow(func() time.Time { return env.now }), WithHub(hub), WithRclone(fake))
	if err != nil {
		t.Fatalf("backup service: %v", err)
	}
	env.svc = svc
	return env
}

func (e *backupTestEnv) seedUser(id, email string) {
	e.t.Helper()
	if _, err := e.st.DB().Exec(`INSERT INTO users (id, email, password_hash, created_at)
		VALUES (?, ?, 'hash', ?)`, id, email, store.FormatTime(e.now)); err != nil {
		e.t.Fatalf("seed user: %v", err)
	}
}

func (e *backupTestEnv) createRemote(ctx context.Context, userID string, in RemoteCreateInput) *RemoteOut {
	e.t.Helper()
	out, err := e.svc.CreateRemote(ctx, userID, in)
	if err != nil {
		e.t.Fatalf("create remote %s: %v", in.Name, err)
	}
	return out
}

//go:fix inline
func stringPtr(v string) *string { return new(v) }

func mustAPIStatus(t *testing.T, err error, status int, msgContains string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %d %q, got nil", status, msgContains)
	}
	var apiErr *httpx.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *httpx.APIError, got %T %v", err, err)
	}
	if apiErr.Status != status {
		t.Fatalf("status = %d, want %d (msg=%q)", apiErr.Status, status, apiErr.Message)
	}
	if msgContains != "" && !strings.Contains(apiErr.Message, msgContains) {
		t.Fatalf("message = %q, want contains %q", apiErr.Message, msgContains)
	}
}

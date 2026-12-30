package ragdocs

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type indexSpec struct {
	content   string
	buildTime string
	model     string
	dim       int
	chunks    int
	vecLen    int // 覆盖向量维度（float 数），0 表示用 dim
	omitMeta  bool
	noChunks  bool
}

func writeIndex(t *testing.T, path string, spec indexSpec) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE chunks (
		id INTEGER PRIMARY KEY, content TEXT NOT NULL, doc_path TEXT NOT NULL,
		doc_title TEXT, section TEXT, url TEXT, vector BLOB NOT NULL);
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`); err != nil {
		t.Fatal(err)
	}
	chunks := spec.chunks
	if chunks == 0 && !spec.noChunks {
		chunks = 1
	}
	if spec.noChunks {
		chunks = 0
	}
	vecFloats := spec.vecLen
	if vecFloats == 0 {
		vecFloats = spec.dim
	}
	if vecFloats <= 0 {
		vecFloats = 2
	}
	vec := make([]byte, vecFloats*4)
	for i := 0; i < vecFloats; i++ {
		binary.LittleEndian.PutUint32(vec[i*4:], math.Float32bits(1.0))
	}
	for i := 1; i <= chunks; i++ {
		if _, err := db.ExecContext(context.Background(), `INSERT INTO chunks VALUES (?, ?, 'doc/path.md', 'title', 'section', 'https://example.test', ?)`,
			i, fmt.Sprintf("%s chunk %d", spec.content, i), vec); err != nil {
			t.Fatal(err)
		}
	}
	if !spec.omitMeta {
		rows := [][2]string{{"embedding_model", spec.model}, {"dim", fmt.Sprintf("%d", spec.dim)}, {"build_time", spec.buildTime}}
		for _, row := range rows {
			if row[1] == "" && row[0] == "embedding_model" {
				continue
			}
			if _, err := db.ExecContext(context.Background(), `INSERT INTO meta VALUES (?, ?)`, row[0], row[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type fakeFetch struct {
	mu       sync.Mutex
	payloads map[string][]byte
	errs     map[string]error
	calls    []string
}

func newFakeFetch() *fakeFetch {
	return &fakeFetch{payloads: map[string][]byte{}, errs: map[string]error{}}
}

func (f *fakeFetch) set(name string, raw []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.payloads[name] = raw
}

func (f *fakeFetch) setErr(name string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[name] = err
}

func (f *fakeFetch) fetch(ctx context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	if err := f.errs[name]; err != nil {
		return nil, err
	}
	raw, ok := f.payloads[name]
	if !ok {
		return nil, fmt.Errorf("unexpected fetch %s", name)
	}
	return append([]byte(nil), raw...), nil
}

func (f *fakeFetch) snapshotCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func TestStatusShapeAndEmptyBundled(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	svc, err := New(Options{
		CacheDir: filepath.Join(root, "cache"), BundledDir: filepath.Join(root, "bundled"),
		EmbeddingModel: "BAAI/bge-m3", Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	st, err := svc.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != "bundled-image" || st.CorpusHash != nil || st.EmbeddingModel == nil || *st.EmbeddingModel != "BAAI/bge-m3" ||
		st.LastCheckedAt != nil || st.LastUpdatedAt != nil || st.LastError != nil || st.RemoteCorpusHash != nil || st.IsLatest != nil {
		t.Fatalf("empty status = %+v", st)
	}
	for lang, ls := range map[string]LanguageStatus{"zh": st.Languages.Zh, "en": st.Languages.En} {
		if ls.BuildTime != nil || ls.ChunkCount != 0 || ls.Dim != 0 {
			t.Fatalf("empty language %s = %+v", lang, ls)
		}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{"source", "corpus_hash", "embedding_model", "languages", "last_checked_at", "last_updated_at", "last_error", "remote_corpus_hash", "is_latest"}
	if len(parsed) != len(wantKeys) {
		t.Fatalf("status keys = %v", parsed)
	}
	for _, k := range wantKeys {
		if _, ok := parsed[k]; !ok {
			t.Fatalf("status missing key %s: %s", k, raw)
		}
	}
	langs := parsed["languages"].(map[string]any)
	zh := langs["zh"].(map[string]any)
	en := langs["en"].(map[string]any)
	for _, m := range []map[string]any{zh, en} {
		if len(m) != 3 || m["build_time"] != nil || m["chunk_count"] != float64(0) || m["dim"] != float64(0) {
			t.Fatalf("languages shape = %s", raw)
		}
	}
	if parsed["source"] != "bundled-image" || parsed["embedding_model"] != "BAAI/bge-m3" {
		t.Fatalf("status values = %s", raw)
	}

	// 损坏/不完整 cache 永不产生非法 source，回退 bundled-image。
	cache := filepath.Join(root, "badcache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docs-index.zh.sqlite", "docs-index.en.sqlite"} {
		if err := os.WriteFile(filepath.Join(cache, name), []byte("not sqlite"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cache, "docs-index.hash"), []byte("h\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc2, err := New(Options{CacheDir: cache, BundledDir: filepath.Join(root, "bundled"), EmbeddingModel: "BAAI/bge-m3"})
	if err != nil {
		t.Fatal(err)
	}
	st2, _ := svc2.Status(context.Background())
	if st2.Source != "bundled-image" || st2.CorpusHash != nil || st2.Languages.Zh.ChunkCount != 0 {
		t.Fatalf("corrupt cache status = %+v", st2)
	}
}

func TestBundledAndRuntimeCacheStatus(t *testing.T) {
	root := t.TempDir()
	bundled := filepath.Join(root, "bundled")
	zhB := writeIndex(t, filepath.Join(bundled, "docs-index.zh.sqlite"), indexSpec{
		content: "old zh", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2, chunks: 2,
	})
	enB := writeIndex(t, filepath.Join(bundled, "docs-index.en.sqlite"), indexSpec{
		content: "old en", buildTime: "2026-01-02T00:00:00Z", model: "test-model", dim: 3, chunks: 1,
	})
	_ = zhB
	_ = enB
	svc, err := New(Options{CacheDir: filepath.Join(root, "cache"), BundledDir: bundled, EmbeddingModel: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := svc.Status(context.Background())
	if st.Source != "bundled-image" || st.CorpusHash != nil ||
		st.Languages.Zh.BuildTime == nil || *st.Languages.Zh.BuildTime != "2026-01-01T00:00:00Z" ||
		st.Languages.Zh.ChunkCount != 2 || st.Languages.Zh.Dim != 2 ||
		st.Languages.En.BuildTime == nil || *st.Languages.En.BuildTime != "2026-01-02T00:00:00Z" ||
		st.Languages.En.ChunkCount != 1 || st.Languages.En.Dim != 3 {
		t.Fatalf("bundled status = %+v", st)
	}

	cache := filepath.Join(root, "cache")
	writeIndex(t, filepath.Join(cache, "docs-index.zh.sqlite"), indexSpec{
		content: "new zh", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2, chunks: 3,
	})
	writeIndex(t, filepath.Join(cache, "docs-index.en.sqlite"), indexSpec{
		content: "new en", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2, chunks: 1,
	})
	if err := os.WriteFile(filepath.Join(cache, "docs-index.hash"), []byte("  hash-1 \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, _ = New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model"})
	st, _ = svc.Status(context.Background())
	if st.Source != "runtime-cache" || st.CorpusHash == nil || *st.CorpusHash != "hash-1" ||
		st.Languages.Zh.ChunkCount != 3 || st.Languages.En.ChunkCount != 1 {
		t.Fatalf("runtime cache status = %+v", st)
	}
	// 空 hash 文件也仍是 runtime-cache + corpus_hash=""。
	if err := os.WriteFile(filepath.Join(cache, "docs-index.hash"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, _ = New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model"})
	st, _ = svc.Status(context.Background())
	if st.Source != "runtime-cache" || st.CorpusHash == nil || *st.CorpusHash != "" {
		t.Fatalf("empty hash cache status = %+v", st)
	}

	// 缓存模型不匹配 → 回退 bundled。
	writeIndex(t, filepath.Join(cache, "docs-index.zh.sqlite"), indexSpec{
		content: "new zh", buildTime: "2026-09-03T12:00:00Z", model: "other-model", dim: 2, chunks: 3,
	})
	if err := os.WriteFile(filepath.Join(cache, "docs-index.hash"), []byte("hash-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, _ = New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model"})
	st, _ = svc.Status(context.Background())
	if st.Source != "bundled-image" || st.CorpusHash != nil || st.Languages.Zh.ChunkCount != 2 {
		t.Fatalf("mismatched cache status = %+v", st)
	}
	// 缓存 chunk 为空 → 回退 bundled。
	writeIndex(t, filepath.Join(cache, "docs-index.zh.sqlite"), indexSpec{
		content: "new zh", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2, noChunks: true,
	})
	svc, _ = New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model"})
	st, _ = svc.Status(context.Background())
	if st.Source != "bundled-image" || st.CorpusHash != nil {
		t.Fatalf("empty chunks cache status = %+v", st)
	}
	// 缓存 dim=0 且 meta 缺失 → 可由向量字节长度推断（2 floats → dim 2）；meta dim="0" 无向量时非法。
	writeIndex(t, filepath.Join(cache, "docs-index.zh.sqlite"), indexSpec{
		content: "new zh", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 0, vecLen: 4, chunks: 1,
	})
	svc, _ = New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model"})
	st, _ = svc.Status(context.Background())
	if st.Source != "runtime-cache" || st.Languages.Zh.Dim != 4 {
		t.Fatalf("inferred dim cache status = %+v", st)
	}
}

func TestCheckLatestSuccessAndFailure(t *testing.T) {
	root := t.TempDir()
	bundled := filepath.Join(root, "bundled")
	writeIndex(t, filepath.Join(bundled, "docs-index.zh.sqlite"), indexSpec{content: "old zh", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2})
	writeIndex(t, filepath.Join(bundled, "docs-index.en.sqlite"), indexSpec{content: "old en", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2})
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	ff := newFakeFetch()
	ff.set("docs-index.hash", []byte("published-corpus-hash\n"))
	svc, err := New(Options{
		CacheDir: filepath.Join(root, "cache"), BundledDir: bundled, EmbeddingModel: "test-model",
		Fetch: ff.fetch, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.CheckLatest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := ff.snapshotCalls(); len(got) != 1 || got[0] != "docs-index.hash" {
		t.Fatalf("check_latest fetched = %v", got)
	}
	if st.RemoteCorpusHash == nil || *st.RemoteCorpusHash != "published-corpus-hash" ||
		st.IsLatest == nil || *st.IsLatest != false || st.LastError != nil ||
		st.LastCheckedAt == nil || *st.LastCheckedAt != "2026-09-03T12:00:00+00:00" ||
		st.Source != "bundled-image" || st.CorpusHash != nil || st.LastUpdatedAt != nil {
		t.Fatalf("check latest status = %+v", st)
	}

	// 有匹配 corpus_hash 时 is_latest=true；last_updated_at 不变。
	cache := filepath.Join(root, "cache2")
	writeIndex(t, filepath.Join(cache, "docs-index.zh.sqlite"), indexSpec{content: "new zh", buildTime: "2026-02-01T00:00:00Z", model: "test-model", dim: 2})
	writeIndex(t, filepath.Join(cache, "docs-index.en.sqlite"), indexSpec{content: "new en", buildTime: "2026-02-01T00:00:00Z", model: "test-model", dim: 2})
	if err := os.WriteFile(filepath.Join(cache, "docs-index.hash"), []byte("same-hash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ff2 := newFakeFetch()
	ff2.set("docs-index.hash", []byte("same-hash"))
	svc2, _ := New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model", Fetch: ff2.fetch, Now: func() time.Time { return now }})
	st2, _ := svc2.CheckLatest(context.Background())
	if st2.IsLatest == nil || *st2.IsLatest != true || st2.Source != "runtime-cache" || st2.CorpusHash == nil || *st2.CorpusHash != "same-hash" {
		t.Fatalf("matching check latest = %+v", st2)
	}

	// 失败：保留 source/corpus/languages/last_updated，只更新 checked/error，remote/is_latest=null；错误截 300。
	longErr := errors.New(strings.Repeat("错", 350))
	ff2.setErr("docs-index.hash", longErr)
	now = now.Add(time.Hour)
	st2, _ = svc2.CheckLatest(context.Background())
	if st2.LastError == nil || len([]rune(*st2.LastError)) != 300 ||
		st2.RemoteCorpusHash != nil || st2.IsLatest != nil ||
		st2.LastCheckedAt == nil || *st2.LastCheckedAt != "2026-09-03T13:00:00+00:00" ||
		st2.Source != "runtime-cache" || st2.CorpusHash == nil || st2.Languages.Zh.ChunkCount != 1 {
		t.Fatalf("check latest failure = %+v", st2)
	}
	// 空 hash → 错误（且不下载索引）。
	ff3 := newFakeFetch()
	ff3.set("docs-index.hash", []byte(" \n"))
	svc3, _ := New(Options{CacheDir: filepath.Join(root, "cache3"), BundledDir: bundled, EmbeddingModel: "test-model", Fetch: ff3.fetch})
	st3, _ := svc3.CheckLatest(context.Background())
	if st3.LastError == nil || !strings.Contains(*st3.LastError, "remote docs-index.hash is empty") || len(ff3.snapshotCalls()) != 1 {
		t.Fatalf("empty hash check = %+v calls=%v", st3, ff3.snapshotCalls())
	}
	// 非法 UTF-8 → 错误。
	ff4 := newFakeFetch()
	ff4.set("docs-index.hash", []byte{0xff, 0xfe})
	svc4, _ := New(Options{CacheDir: filepath.Join(root, "cache4"), BundledDir: bundled, EmbeddingModel: "test-model", Fetch: ff4.fetch})
	st4, _ := svc4.CheckLatest(context.Background())
	if st4.LastError == nil {
		t.Fatal("invalid utf8 hash accepted")
	}
}

func TestRefreshDownloadsValidatesPersistsAndReloads(t *testing.T) {
	root := t.TempDir()
	bundled := filepath.Join(root, "bundled")
	writeIndex(t, filepath.Join(bundled, "docs-index.zh.sqlite"), indexSpec{content: "old zh", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2})
	writeIndex(t, filepath.Join(bundled, "docs-index.en.sqlite"), indexSpec{content: "old en", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2})
	cache := filepath.Join(root, "cache")
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	zhNew := writeIndex(t, filepath.Join(root, "remote", "zh.sqlite"), indexSpec{content: "new zh", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 4, chunks: 3})
	enNew := writeIndex(t, filepath.Join(root, "remote", "en.sqlite"), indexSpec{content: "new en", buildTime: "2026-09-03T12:30:00Z", model: "test-model", dim: 4, chunks: 2})
	ff := newFakeFetch()
	ff.set("docs-index.hash", []byte("new-corpus-hash\n"))
	ff.set("docs-index.zh.sqlite", zhNew)
	ff.set("docs-index.en.sqlite", enNew)
	svc, err := New(Options{
		CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model", Fetch: ff.fetch,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ff.snapshotCalls(), ","); got != "docs-index.hash,docs-index.zh.sqlite,docs-index.en.sqlite" {
		t.Fatalf("refresh fetch order = %s", got)
	}
	if st.Source != "runtime-cache" || st.CorpusHash == nil || *st.CorpusHash != "new-corpus-hash" ||
		st.LastCheckedAt == nil || *st.LastCheckedAt != "2026-09-03T12:00:00+00:00" ||
		st.LastUpdatedAt == nil || *st.LastUpdatedAt != "2026-09-03T12:00:00+00:00" ||
		st.RemoteCorpusHash == nil || *st.RemoteCorpusHash != "new-corpus-hash" ||
		st.IsLatest == nil || *st.IsLatest != true || st.LastError != nil ||
		st.Languages.Zh.BuildTime == nil || *st.Languages.Zh.BuildTime != "2026-09-03T12:00:00Z" ||
		st.Languages.Zh.ChunkCount != 3 || st.Languages.Zh.Dim != 4 ||
		st.Languages.En.BuildTime == nil || *st.Languages.En.BuildTime != "2026-09-03T12:30:00Z" ||
		st.Languages.En.ChunkCount != 2 || st.Languages.En.Dim != 4 {
		t.Fatalf("refreshed status = %+v", st)
	}
	// cache 三文件为下载内容；hash 末尾固定换行。
	for name, want := range map[string][]byte{
		"docs-index.zh.sqlite": zhNew, "docs-index.en.sqlite": enNew, "docs-index.hash": []byte("new-corpus-hash\n"),
	} {
		got, err := os.ReadFile(filepath.Join(cache, name))
		if err != nil || string(got) != string(want) {
			t.Fatalf("cache %s mismatch len=%d err=%v", name, len(got), err)
		}
	}
	// 无残留临时目录/临时文件。
	entries, _ := os.ReadDir(root)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "rag-index-") {
			t.Fatalf("temp dir left: %s", ent.Name())
		}
	}
	active := svc.ActiveIndexes()
	if active["zh"].Path != filepath.Join(cache, "docs-index.zh.sqlite") || active["zh"].ChunkCount != 3 || active["en"].Dim != 4 {
		t.Fatalf("active indexes = %+v", active)
	}

	// 重启：新实例从 cache 加载同一状态。
	svcReload, _ := New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model", Now: func() time.Time { return now }})
	reloaded, _ := svcReload.Status(context.Background())
	if reloaded.Source != "runtime-cache" || reloaded.CorpusHash == nil || *reloaded.CorpusHash != "new-corpus-hash" ||
		reloaded.Languages.Zh.BuildTime == nil || *reloaded.Languages.Zh.BuildTime != "2026-09-03T12:00:00Z" ||
		reloaded.Languages.Zh.ChunkCount != 3 || reloaded.Languages.En.ChunkCount != 2 {
		t.Fatalf("reloaded status = %+v", reloaded)
	}

	// 同 hash：只 GET hash，不下载/不改 source、languages、last_updated_at；清 last_error。
	now = now.Add(time.Hour)
	ff2 := newFakeFetch()
	ff2.set("docs-index.hash", []byte("new-corpus-hash"))
	svc2, _ := New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model", Fetch: ff2.fetch, Now: func() time.Time { return now }})
	st2, _ := svc2.Refresh(context.Background())
	if got := ff2.snapshotCalls(); len(got) != 1 || got[0] != "docs-index.hash" {
		t.Fatalf("same-hash refresh fetched = %v", got)
	}
	if st2.Source != "runtime-cache" || *st2.CorpusHash != "new-corpus-hash" ||
		*st2.LastCheckedAt != "2026-09-03T13:00:00+00:00" ||
		st2.LastUpdatedAt != nil ||
		st2.IsLatest == nil || *st2.IsLatest != true || st2.LastError != nil ||
		st2.Languages.Zh.ChunkCount != 3 || st2.Languages.Zh.BuildTime == nil || *st2.Languages.Zh.BuildTime != "2026-09-03T12:00:00Z" {
		t.Fatalf("same hash status = %+v", st2)
	}
}

func TestRefreshFailuresKeepOldCacheAndActive(t *testing.T) {
	root := t.TempDir()
	bundled := filepath.Join(root, "bundled")
	writeIndex(t, filepath.Join(bundled, "docs-index.zh.sqlite"), indexSpec{content: "bundled zh", buildTime: "2025-01-01T00:00:00Z", model: "test-model", dim: 2})
	writeIndex(t, filepath.Join(bundled, "docs-index.en.sqlite"), indexSpec{content: "bundled en", buildTime: "2025-01-01T00:00:00Z", model: "test-model", dim: 2})
	cache := filepath.Join(root, "cache")
	oldZh := writeIndex(t, filepath.Join(cache, "docs-index.zh.sqlite"), indexSpec{content: "old zh", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2, chunks: 2})
	oldEn := writeIndex(t, filepath.Join(cache, "docs-index.en.sqlite"), indexSpec{content: "old en", buildTime: "2026-01-02T00:00:00Z", model: "test-model", dim: 2, chunks: 1})
	if err := os.WriteFile(filepath.Join(cache, "docs-index.hash"), []byte("old-hash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		setup    func(*fakeFetch)
		wantCall string
	}{
		{
			name: "invalid en sqlite",
			setup: func(ff *fakeFetch) {
				ff.set("docs-index.hash", []byte("new-hash\n"))
				ff.set("docs-index.zh.sqlite", writeIndex(t, filepath.Join(root, "new", "zh.sqlite"), indexSpec{content: "new zh", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2}))
				ff.set("docs-index.en.sqlite", []byte("not sqlite"))
			},
			wantCall: "docs-index.en.sqlite",
		},
		{
			name: "zh fetch fails before en",
			setup: func(ff *fakeFetch) {
				ff.set("docs-index.hash", []byte("new-hash\n"))
				ff.setErr("docs-index.zh.sqlite", errors.New("network down"))
				ff.set("docs-index.en.sqlite", []byte("ignored"))
			},
			wantCall: "docs-index.zh.sqlite",
		},
		{
			name: "model mismatch leaves old",
			setup: func(ff *fakeFetch) {
				ff.set("docs-index.hash", []byte("new-hash\n"))
				ff.set("docs-index.zh.sqlite", writeIndex(t, filepath.Join(root, "wrong", "zh.sqlite"), indexSpec{content: "new zh", buildTime: "2026-09-03T12:00:00Z", model: "wrong-model", dim: 2}))
				ff.set("docs-index.en.sqlite", writeIndex(t, filepath.Join(root, "wrong", "en.sqlite"), indexSpec{content: "new en", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2}))
			},
			wantCall: "docs-index.en.sqlite",
		},
		{
			name: "empty chunks invalid dim",
			setup: func(ff *fakeFetch) {
				ff.set("docs-index.hash", []byte("new-hash\n"))
				ff.set("docs-index.zh.sqlite", writeIndex(t, filepath.Join(root, "empty", "zh.sqlite"), indexSpec{content: "x", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: -1, chunks: 1, vecLen: 2}))
				ff.set("docs-index.en.sqlite", writeIndex(t, filepath.Join(root, "empty", "en.sqlite"), indexSpec{content: "new en", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2}))
			},
			wantCall: "docs-index.en.sqlite",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFakeFetch()
			tc.setup(ff)
			svc, err := New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model", Fetch: ff.fetch, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			before, _ := svc.Status(context.Background())
			st, err := svc.Refresh(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			calls := ff.snapshotCalls()
			if len(calls) < 2 || calls[0] != "docs-index.hash" {
				t.Fatalf("calls = %v", calls)
			}
			if strings.Contains(tc.name, "before en") {
				if len(calls) != 2 {
					t.Fatalf("en should not be fetched after zh failure: %v", calls)
				}
			}
			if st.Source != before.Source || st.CorpusHash == nil || *st.CorpusHash != "old-hash" ||
				st.Languages.Zh.BuildTime == nil || *st.Languages.Zh.BuildTime != "2026-01-01T00:00:00Z" ||
				st.LastUpdatedAt != nil ||
				st.LastCheckedAt == nil || *st.LastCheckedAt != "2026-09-03T12:00:00+00:00" ||
				st.RemoteCorpusHash == nil || *st.RemoteCorpusHash != "new-hash" ||
				st.IsLatest == nil || *st.IsLatest != false || st.LastError == nil || *st.LastError == "" ||
				len([]rune(*st.LastError)) > 300 {
				t.Fatalf("failure status = %+v (before=%+v)", st, before)
			}
			// 旧 cache 三文件未触碰，活动路径仍为旧索引。
			gotZh, _ := os.ReadFile(filepath.Join(cache, "docs-index.zh.sqlite"))
			gotEn, _ := os.ReadFile(filepath.Join(cache, "docs-index.en.sqlite"))
			gotHash, _ := os.ReadFile(filepath.Join(cache, "docs-index.hash"))
			if string(gotZh) != string(oldZh) || string(gotEn) != string(oldEn) || string(gotHash) != "old-hash\n" {
				t.Fatal("failed refresh modified old cache files")
			}
			cur, _ := svc.Status(context.Background())
			if cur.Languages.Zh.ChunkCount != 2 || cur.Languages.En.ChunkCount != 1 || *cur.CorpusHash != "old-hash" {
				t.Fatalf("active status changed after failure: %+v", cur)
			}
		})
	}

	// hash 获取失败：remote/is_latest=null，保留旧状态，错误截 300。
	ff := newFakeFetch()
	ff.setErr("docs-index.hash", errors.New(strings.Repeat("x", 350)))
	svc, _ := New(Options{CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model", Fetch: ff.fetch, Now: func() time.Time { return now }})
	st, _ := svc.Refresh(context.Background())
	if st.LastError == nil || len([]rune(*st.LastError)) != 300 ||
		st.RemoteCorpusHash != nil || st.IsLatest != nil ||
		st.Source != "runtime-cache" || st.CorpusHash == nil || *st.CorpusHash != "old-hash" ||
		st.LastCheckedAt == nil || *st.LastCheckedAt != "2026-09-03T12:00:00+00:00" {
		t.Fatalf("hash failure refresh = %+v", st)
	}
	if got := ff.snapshotCalls(); len(got) != 1 || got[0] != "docs-index.hash" {
		t.Fatalf("hash failure fetched = %v", got)
	}
}

func TestHTTPFetchRedirectStatusTimeout(t *testing.T) {
	root := t.TempDir()
	bundled := filepath.Join(root, "bundled")
	zh := writeIndex(t, filepath.Join(root, "zh.sqlite"), indexSpec{content: "zh", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2})
	en := writeIndex(t, filepath.Join(root, "en.sqlite"), indexSpec{content: "en", buildTime: "2026-09-03T12:00:00Z", model: "test-model", dim: 2})
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/ok/docs-index.hash":
			_, _ = w.Write([]byte("h-http\n"))
		case "/ok/docs-index.zh.sqlite":
			_, _ = w.Write(zh)
		case "/ok/docs-index.en.sqlite":
			_, _ = w.Write(en)
		case "/404/docs-index.hash":
			http.NotFound(w, r)
		case "/slow/docs-index.hash":
			time.Sleep(300 * time.Millisecond)
			_, _ = w.Write([]byte("late"))
		case "/redir/docs-index.hash":
			http.Redirect(w, r, "/ok/docs-index.hash", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// 默认 HTTP 下载：hash + zh + en 顺序。
	svc, _ := New(Options{
		CacheDir: filepath.Join(root, "cache-http"), BundledDir: bundled, EmbeddingModel: "test-model",
		SourceURL: server.URL + "/ok/", Timeout: 2 * time.Second,
	})
	st, _ := svc.Refresh(context.Background())
	if st.Source != "runtime-cache" || st.CorpusHash == nil || *st.CorpusHash != "h-http" || st.LastError != nil {
		t.Fatalf("http refresh status = %+v", st)
	}
	mu.Lock()
	gotPaths := strings.Join(paths, ",")
	mu.Unlock()
	if !strings.Contains(gotPaths, "/ok/docs-index.hash,/ok/docs-index.zh.sqlite,/ok/docs-index.en.sqlite") {
		t.Fatalf("http paths = %s", gotPaths)
	}

	// 404 → error，保留 bundled。
	svc404, _ := New(Options{CacheDir: filepath.Join(root, "cache-404"), BundledDir: bundled, EmbeddingModel: "test-model", SourceURL: server.URL + "/404"})
	st404, _ := svc404.CheckLatest(context.Background())
	if st404.LastError == nil || !strings.Contains(*st404.LastError, "404") || st404.IsLatest != nil || st404.RemoteCorpusHash != nil {
		t.Fatalf("404 check status = %+v", st404)
	}
	// 重定向不跟随（3xx 直接报错；若被跟随会落到 /ok 成功）。
	svcRedir, _ := New(Options{CacheDir: filepath.Join(root, "cache-redir"), BundledDir: bundled, EmbeddingModel: "test-model", SourceURL: server.URL + "/redir"})
	stRedir, _ := svcRedir.CheckLatest(context.Background())
	if stRedir.LastError == nil || stRedir.RemoteCorpusHash != nil {
		t.Fatalf("redirect check followed unexpectedly: %+v", stRedir)
	}
	// 超时。
	svcSlow, _ := New(Options{CacheDir: filepath.Join(root, "cache-slow"), BundledDir: bundled, EmbeddingModel: "test-model", SourceURL: server.URL + "/slow", Timeout: 40 * time.Millisecond})
	start := time.Now()
	stSlow, _ := svcSlow.CheckLatest(context.Background())
	if stSlow.LastError == nil || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("timeout check = %+v elapsed=%v", stSlow, time.Since(start))
	}
	// source_url 为空（无 fetch override）→ 明确错误，不联网。
	svcEmpty, _ := New(Options{CacheDir: filepath.Join(root, "cache-empty"), BundledDir: bundled, EmbeddingModel: "test-model"})
	stEmpty, _ := svcEmpty.CheckLatest(context.Background())
	if stEmpty.LastError == nil || !strings.Contains(*stEmpty.LastError, "RAG_INDEX_SOURCE_URL is empty") {
		t.Fatalf("empty source status = %+v", stEmpty)
	}
}

func TestBackgroundLoopRefreshAndCancel(t *testing.T) {
	root := t.TempDir()
	ff := newFakeFetch()
	ff.set("docs-index.hash", []byte("h\n"))
	svc, _ := New(Options{
		CacheDir: filepath.Join(root, "cache"), BundledDir: filepath.Join(root, "bundled"),
		EmbeddingModel: "test-model", Fetch: ff.fetch, Interval: 25 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	svc.StartBackground(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(ff.snapshotCalls()) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	time.Sleep(80 * time.Millisecond)
	n := len(ff.snapshotCalls())
	if n < 2 {
		t.Fatalf("background refresh calls = %d, want >=2 (immediate + ticker)", n)
	}
	// cancel 后不再增长（容忍在 cancel 时已在进行中的一次）。
	time.Sleep(100 * time.Millisecond)
	if later := len(ff.snapshotCalls()); later > n+1 {
		t.Fatalf("background kept refreshing after cancel: %d -> %d", n, later)
	}
	// interval<=0 不启动。
	ff2 := newFakeFetch()
	svc2, _ := New(Options{CacheDir: filepath.Join(root, "cache2"), BundledDir: filepath.Join(root, "bundled"), EmbeddingModel: "test-model", Fetch: ff2.fetch, Interval: 0})
	svc2.StartBackground(context.Background())
	time.Sleep(60 * time.Millisecond)
	if calls := ff2.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("disabled background fetched %v", calls)
	}
}

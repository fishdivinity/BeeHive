package ragdocs

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type searchChunk struct {
	id      int
	content string
	path    string
	title   string
	section string
	url     string
	vector  []float32
}

func writeSearchIndex(t *testing.T, path string, chunks []searchChunk, ftsCols int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE chunks (
		id INTEGER PRIMARY KEY, content TEXT NOT NULL, doc_path TEXT NOT NULL,
		doc_title TEXT, section TEXT, url TEXT, vector BLOB NOT NULL);
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`); err != nil {
		t.Fatal(err)
	}
	if ftsCols > 0 {
		cols := "content, doc_title, section"
		if ftsCols == 1 {
			cols = "content"
		}
		if _, err := db.ExecContext(context.Background(), `CREATE VIRTUAL TABLE chunks_fts USING fts5(`+cols+`, tokenize='trigram')`); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range chunks {
		vec := make([]byte, len(c.vector)*4)
		for i, f := range c.vector {
			binary.LittleEndian.PutUint32(vec[i*4:], math.Float32bits(f))
		}
		if _, err := db.ExecContext(context.Background(), `INSERT INTO chunks (id, content, doc_path, doc_title, section, url, vector) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			c.id, c.content, c.path, c.title, c.section, c.url, vec); err != nil {
			t.Fatal(err)
		}
		switch ftsCols {
		case 3:
			if _, err := db.ExecContext(context.Background(), `INSERT INTO chunks_fts(rowid, content, doc_title, section) VALUES (?, ?, ?, ?)`,
				c.id, c.content, c.title, c.section); err != nil {
				t.Fatal(err)
			}
		case 1:
			if _, err := db.ExecContext(context.Background(), `INSERT INTO chunks_fts(rowid, content) VALUES (?, ?)`, c.id, c.content); err != nil {
				t.Fatal(err)
			}
		}
	}
	dim := 0
	if len(chunks) > 0 {
		dim = len(chunks[0].vector)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO meta VALUES ('dim', ?), ('embedding_model', 'test-model'), ('build_time', '2026-01-01T00:00:00Z')`, dim); err != nil {
		t.Fatal(err)
	}
}

func hybridFixture(t *testing.T) *LoadedIndex {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docs-index.zh.sqlite")
	writeSearchIndex(t, path, []searchChunk{
		{id: 1, content: "# 交易记录\n\n编辑一笔交易的通用说明。", path: "record/edit.md", title: "交易记录", section: "编辑交易", url: "https://example.test/1", vector: []float32{1, 0}},
		{id: 2, content: "# 交易附件\n\n长按要删除的附件图片并确认删除。", path: "record/attachment.md", title: "交易附件", section: "删除附件", url: "https://example.test/2", vector: []float32{0, 1}},
	}, 3)
	_, idx, err := loadIndexFile(path, "zh", true)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func TestHybridSearchPromotesKeywordOverVectorOnly(t *testing.T) {
	idx := hybridFixture(t)
	for _, query := range []string{"删除附件", "如何删除附件", "如何删除，附件？"} {
		result := idx.HybridSearch(query, []float64{1, 0}, 1, 2, 2)
		if len(result) != 1 || result[0].Chunk.ID != 2 {
			t.Fatalf("query %q: got %+v", query, result)
		}
	}
}

func TestHybridSearchRRFScoreAndTieByChunkID(t *testing.T) {
	idx := hybridFixture(t)
	// 同分：仅向量 [0,1] 时 id2 排第一；把 k 扩大并检查分数为 1/(60+1)。
	res := idx.HybridSearch("zzz", []float64{0, 1}, 2, 2, 2)
	if len(res) != 2 || res[0].Chunk.ID != 2 || res[0].Score != 1.0/61.0 {
		t.Fatalf("unexpected RRF: %+v", res)
	}
	// 零分合并时按 chunk_id 升序（这里两向量同分，默认 tie 由 id 升序在 Search 内已定）。
	idx2Path := filepath.Join(t.TempDir(), "docs-index.en.sqlite")
	writeSearchIndex(t, idx2Path, []searchChunk{
		{id: 3, content: "same text", path: "a", title: "a", section: "s", url: "u", vector: []float32{1, 0}},
		{id: 1, content: "same text", path: "b", title: "b", section: "s", url: "u", vector: []float32{1, 0}},
	}, 0)
	_, idx2, err := loadIndexFile(idx2Path, "en", true)
	if err != nil {
		t.Fatal(err)
	}
	vec := idx2.Search([]float64{2, 0}, 2)
	if len(vec) != 2 || vec[0].Chunk.ID != 1 || vec[1].Chunk.ID != 3 {
		t.Fatalf("vector tie order = %+v", vec)
	}
}

func TestVectorSearchNormalizationAndErrors(t *testing.T) {
	idx := hybridFixture(t)
	// query 不需要预先归一化；缩放不影响分数。
	a := idx.Search([]float64{1, 0}, 2)
	b := idx.Search([]float64{5, 0}, 2)
	if len(a) != 2 || len(b) != 2 || a[0].Chunk.ID != 1 || b[0].Chunk.ID != 1 {
		t.Fatalf("normalized search mismatch: %+v %+v", a, b)
	}
	if math.Abs(a[0].Score-1.0) > 1e-6 {
		t.Fatalf("score=%v", a[0].Score)
	}
	if got := idx.Search([]float64{0, 0}, 2); got != nil {
		t.Fatalf("zero vector should be empty: %+v", got)
	}
	if got := idx.Search([]float64{1, 0, 0}, 2); got != nil {
		t.Fatalf("dim mismatch should be empty: %+v", got)
	}
	if got := idx.Search([]float64{1, 0}, 0); got != nil {
		t.Fatalf("k=0 should be empty: %+v", got)
	}
	empty := &LoadedIndex{Lang: "zh"}
	if got := empty.HybridSearch("anything", []float64{1}, 4, 12, 12); got != nil {
		t.Fatalf("empty index hybrid = %+v", got)
	}
}

func TestHybridFallsBackWhenFTSMissingOrBroken(t *testing.T) {
	// 无 chunks_fts 表（仅向量索引）：只走向量。
	path := filepath.Join(t.TempDir(), "docs-index.zh.sqlite")
	writeSearchIndex(t, path, []searchChunk{
		{id: 1, content: "aaa", path: "a", title: "a", section: "s", url: "u", vector: []float32{0, 1}},
		{id: 2, content: "bbb", path: "b", title: "b", section: "s", url: "u", vector: []float32{1, 0}},
	}, 0)
	_, idx, err := loadIndexFile(path, "zh", true)
	if err != nil {
		t.Fatal(err)
	}
	res := idx.HybridSearch("bbb", []float64{1, 0}, 1, 2, 2)
	if len(res) != 1 || res[0].Chunk.ID != 2 {
		t.Fatalf("vector fallback = %+v", res)
	}
	// FTS 表列数不匹配导致 bm25 权重报错：静默忽略关键词，保留向量结果。
	badPath := filepath.Join(t.TempDir(), "docs-index.en.sqlite")
	writeSearchIndex(t, badPath, []searchChunk{
		{id: 1, content: "kw", path: "a", title: "a", section: "s", url: "u", vector: []float32{0, 1}},
		{id: 2, content: "kw", path: "b", title: "b", section: "s", url: "u", vector: []float32{1, 0}},
	}, 1)
	_, badIdx, err := loadIndexFile(badPath, "en", true)
	if err != nil {
		t.Fatal(err)
	}
	if ids := badIdx.keywordChunkIDs("kw search", 2); ids != nil {
		t.Fatalf("bad fts should degrade to nil: %v", ids)
	}
	res = badIdx.HybridSearch("kw", []float64{1, 0}, 1, 2, 2)
	if len(res) != 1 || res[0].Chunk.ID != 2 {
		t.Fatalf("broken fts fallback = %+v", res)
	}
	// 查询不足 3 个字符：无关键词结果。
	idxNoShort := hybridFixture(t)
	if ids := idxNoShort.keywordChunkIDs("删除", 12); len(ids) != 0 {
		t.Fatalf("short query keyword ids = %v", ids)
	}
}

func TestNormalizeLang(t *testing.T) {
	cases := map[string]string{"": "en", "zh": "zh", "zh-CN": "zh", "zh_TW": "zh", "en": "en", "EN": "en", "fr": "en", "zh-hant": "zh"}
	for input, want := range cases {
		if got := NormalizeLang(input); got != want {
			t.Fatalf("NormalizeLang(%q)=%q want %q", input, got, want)
		}
	}
}

func TestServiceIndexAndRefreshInvalidateCache(t *testing.T) {
	root := t.TempDir()
	bundled := filepath.Join(root, "bundled")
	writeIndex(t, filepath.Join(bundled, "docs-index.zh.sqlite"), indexSpec{content: "old-zh", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2, chunks: 2})
	writeIndex(t, filepath.Join(bundled, "docs-index.en.sqlite"), indexSpec{content: "old-en", buildTime: "2026-01-01T00:00:00Z", model: "test-model", dim: 2, chunks: 1})
	// 新索引经临时目录生成字节
	newDir := filepath.Join(root, "new")
	zhPath := filepath.Join(newDir, "docs-index.zh.sqlite")
	enPath := filepath.Join(newDir, "docs-index.en.sqlite")
	writeSearchIndex(t, zhPath, []searchChunk{
		{id: 7, content: "fresh zh content 删除附件", path: "p", title: "T", section: "S", url: "u", vector: []float32{1, 0}},
	}, 3)
	writeIndex(t, enPath, indexSpec{content: "fresh en", buildTime: "2026-09-01T00:00:00Z", model: "test-model", dim: 2, chunks: 1})
	zhBytes, err := os.ReadFile(zhPath)
	if err != nil {
		t.Fatal(err)
	}
	enBytes, err := os.ReadFile(enPath)
	if err != nil {
		t.Fatal(err)
	}
	ff := newFakeFetch()
	ff.set("docs-index.hash", []byte("hash-new\n"))
	ff.set("docs-index.zh.sqlite", zhBytes)
	ff.set("docs-index.en.sqlite", enBytes)
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	cache := filepath.Join(root, "cache")
	svc, err := New(Options{
		CacheDir: cache, BundledDir: bundled, EmbeddingModel: "test-model",
		Fetch: ff.fetch, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	idx, err := svc.Index(ctx, "zh")
	if err != nil {
		t.Fatal(err)
	}
	if idx.ChunkCount != 2 || !strings.Contains(idx.Chunks[0].Content, "old-zh") {
		t.Fatalf("initial index = %+v", idx.Chunks)
	}
	if _, err := svc.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	refreshed, err := svc.Index(ctx, "zh")
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.ChunkCount != 1 || refreshed.Chunks[0].ID != 7 || !strings.Contains(refreshed.Chunks[0].Content, "fresh zh") {
		t.Fatalf("refreshed index = %+v", refreshed.Chunks)
	}
	// 刷新失败保留旧检索索引。
	ff.set("docs-index.hash", []byte("hash-newer\n"))
	ff.setErr("docs-index.zh.sqlite", errors.New("network down"))
	st, err := svc.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.LastError == nil || !strings.Contains(*st.LastError, "network down") {
		t.Fatalf("refresh failure status = %+v", st)
	}
	still, err := svc.Index(ctx, "zh")
	if err != nil {
		t.Fatal(err)
	}
	if still.ChunkCount != 1 || still.Chunks[0].ID != 7 {
		t.Fatalf("failed refresh should keep active index: %+v", still.Chunks)
	}
	// Service.HybridSearch 走同一缓存；en 规范化 zh-CN → zh。
	found, err := svc.HybridSearch(ctx, "zh-CN", "删除附件", []float64{0, 1}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Chunk.ID != 7 {
		t.Fatalf("service hybrid search = %+v", found)
	}
}

package ragdocs

import (
	"context"
	"database/sql"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	rrfOffset             = 60.0
	minTrigramQueryChars  = 3
	defaultHybridVectorK  = 12
	defaultHybridKeywordK = 12
)

var (
	cjkRunRe    = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)
	asciiWordRe = regexp.MustCompile(`[A-Za-z0-9_]+`)
)

// NormalizeLang 对齐上游 docs_index._normalize_lang：
// 空 → en；去空白转小写、下划线转连字符；zh 开头 → zh，其余 → en。
func NormalizeLang(lang string) string {
	if lang == "" {
		return "en"
	}
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-"))
	if strings.HasPrefix(s, "zh") {
		return "zh"
	}
	return "en"
}

// Search 对齐上游 DocsIndex.search：query 向量先 L2 归一化后与行向量点积取 top-K。
func (l *LoadedIndex) Search(queryVector []float64, k int) []RetrievedChunk {
	if l == nil || len(l.Chunks) == 0 || k <= 0 {
		return nil
	}
	// 先用 float32 收窄（对应 np.asarray(..., dtype=np.float32)）。
	q := make([]float32, len(queryVector))
	var norm float64
	for i, v := range queryVector {
		f := float32(v)
		q[i] = f
		norm += float64(f) * float64(f)
	}
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil
	}
	norm = math.Sqrt(norm)
	if len(q) != l.Dim {
		return nil
	}
	// 索引 meta dim 与实际向量列数不一致时无法点积：按维度不符返回空。
	if l.vecLen <= 0 || len(q) != l.vecLen {
		return nil
	}
	for i := range q {
		q[i] = float32(float64(q[i]) / norm)
	}
	type scored struct {
		pos   int
		id    int
		score float32
	}
	all := make([]scored, len(l.Chunks))
	for pos, chunk := range l.Chunks {
		base := pos * l.vecLen
		var dot float32
		for j := 0; j < l.vecLen; j++ {
			dot += l.matrix[base+j] * q[j]
		}
		all[pos] = scored{pos: pos, id: chunk.ID, score: dot}
	}
	sort.Slice(all, func(a, b int) bool {
		if all[a].score != all[b].score {
			return all[a].score > all[b].score
		}
		return all[a].id < all[b].id
	})
	actualK := min(k, len(all))
	out := make([]RetrievedChunk, 0, actualK)
	for _, item := range all[:actualK] {
		out = append(out, RetrievedChunk{Chunk: l.Chunks[item.pos], Score: float64(item.score)})
	}
	return out
}

// HybridSearch 对齐上游 DocsIndex.hybrid_search（向量 + FTS5 关键词 RRF，offset 60）。
func (l *LoadedIndex) HybridSearch(query string, queryVector []float64, k, vectorK, keywordK int) []RetrievedChunk {
	if l == nil || len(l.Chunks) == 0 || k <= 0 {
		return nil
	}
	if vectorK < 0 {
		vectorK = 0
	}
	if keywordK < 0 {
		keywordK = 0
	}
	vectorResults := l.Search(queryVector, vectorK)
	keywordIDs := l.keywordChunkIDs(query, keywordK)

	fused := map[int]float64{}
	for rank, result := range vectorResults {
		fused[result.Chunk.ID] += 1.0 / (rrfOffset + float64(rank+1))
	}
	for rank, chunkID := range keywordIDs {
		fused[chunkID] += 1.0 / (rrfOffset + float64(rank+1))
	}
	type ranked struct {
		id    int
		score float64
	}
	rows := make([]ranked, 0, len(fused))
	for id, score := range fused {
		rows = append(rows, ranked{id: id, score: score})
	}
	sort.Slice(rows, func(a, b int) bool {
		if rows[a].score != rows[b].score {
			return rows[a].score > rows[b].score
		}
		return rows[a].id < rows[b].id
	})
	if len(rows) > k {
		rows = rows[:k]
	}
	out := make([]RetrievedChunk, 0, len(rows))
	for _, r := range rows {
		pos, ok := l.positions[r.id]
		if !ok {
			continue
		}
		out = append(out, RetrievedChunk{Chunk: l.Chunks[pos], Score: r.score})
	}
	return out
}

// keywordChunkIDs 对齐上游 _keyword_chunk_ids：中文整串 + 英文数字 token 切 3-gram，
// 引号短语 OR 进 FTS5（bm25 权重 1/5/4）；索引没有 chunks_fts 表或遇到任何 SQLite 错误都静默降级。
func (l *LoadedIndex) keywordChunkIDs(query string, limit int) []int {
	normalized := strings.TrimSpace(query)
	if l == nil || limit <= 0 || utf8.RuneCountInString(normalized) < minTrigramQueryChars {
		return nil
	}
	chineseText := strings.Join(cjkRunRe.FindAllString(normalized, -1), "")
	var tokens []string
	if chineseText != "" {
		tokens = append(tokens, chineseText)
	}
	tokens = append(tokens, asciiWordRe.FindAllString(normalized, -1)...)

	var trigrams []string
	seen := map[string]struct{}{}
	for _, token := range tokens {
		runes := []rune(token)
		for offset := 0; offset+minTrigramQueryChars <= len(runes); offset++ {
			trigram := string(runes[offset : offset+minTrigramQueryChars])
			if _, ok := seen[trigram]; ok {
				continue
			}
			seen[trigram] = struct{}{}
			trigrams = append(trigrams, trigram)
		}
	}
	if len(trigrams) == 0 {
		return nil
	}
	parts := make([]string, len(trigrams))
	for i, tri := range trigrams {
		parts[i] = `"` + strings.ReplaceAll(tri, `"`, `""`) + `"`
	}
	phrase := strings.Join(parts, " OR ")

	if _, err := os.Stat(l.Path); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", l.Path)
	if err != nil {
		return nil
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(context.Background(), `
		SELECT rowid
		FROM chunks_fts
		WHERE chunks_fts MATCH ?
		ORDER BY bm25(chunks_fts, 1.0, 5.0, 4.0)
		LIMIT ?`, phrase, limit)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []int
	for rows.Next() {
		var rowid int64
		if err := rows.Scan(&rowid); err != nil {
			return nil
		}
		id := int(rowid)
		if _, ok := l.positions[id]; !ok {
			continue
		}
		out = append(out, id)
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

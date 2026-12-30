package ragdocs

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

// loadSQLiteIndex 读取 DocsIndex._load 关心的元数据与 chunks 形状。
// 文件不存在返回空索引（bundled 缺失时上游同样优雅降级）。
func loadSQLiteIndex(path, lang string) (IndexInfo, error) {
	info, _, err := loadIndexFile(path, lang, false)
	return info, err
}

// DocChunk 对齐上游 docs_index.DocChunk（不含向量）。
type DocChunk struct {
	ID       int
	Content  string
	DocPath  string
	DocTitle string
	Section  string
	URL      string
}

// RetrievedChunk 对齐上游 docs_index.RetrievedChunk。
type RetrievedChunk struct {
	Chunk DocChunk
	Score float64
}

// LoadedIndex 是单语言索引的可检索内存形态：chunk 元信息 + L2 归一化向量。
type LoadedIndex struct {
	Lang           string
	Path           string
	EmbeddingModel *string
	BuildTime      *string
	Dim            int
	ChunkCount     int
	Chunks         []DocChunk

	// positions 是 chunk id → Chunks 下标，FTS5 命中按 rowid 查回。
	positions map[int]int
	// vecLen 是每行实际 float32 数；matrix 是行归一化后的扁平矩阵。
	vecLen int
	matrix []float32
}

// IsEmpty 对齐上游 DocsIndex.is_empty。
func (l *LoadedIndex) IsEmpty() bool {
	return l == nil || len(l.Chunks) == 0
}

func loadIndexFile(path, lang string, withChunks bool) (IndexInfo, *LoadedIndex, error) {
	info := IndexInfo{Language: lang, Path: path}
	loaded := &LoadedIndex{Lang: lang, Path: path, positions: map[int]int{}}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return info, loaded, nil
		}
		return info, loaded, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return info, loaded, err
	}
	defer func() { _ = db.Close() }()

	metaRows, err := db.QueryContext(context.Background(), `SELECT key, value FROM meta`)
	if err != nil {
		return info, loaded, fmt.Errorf("read meta: %w", err)
	}
	for metaRows.Next() {
		var key string
		var value sql.NullString
		if err := metaRows.Scan(&key, &value); err != nil {
			_ = metaRows.Close()
			return info, loaded, err
		}
		if !value.Valid {
			continue
		}
		switch key {
		case "embedding_model":
			v := value.String
			info.EmbeddingModel = &v
		case "dim":
			if n, err := strconv.Atoi(strings.TrimSpace(value.String)); err == nil {
				info.Dim = n
			}
		case "build_time":
			v := value.String
			info.BuildTime = &v
		}
	}
	if err := metaRows.Err(); err != nil {
		_ = metaRows.Close()
		return info, loaded, err
	}
	_ = metaRows.Close()

	count := 0
	firstLen := -1
	var vectorsBytes [][]byte
	if withChunks {
		chunkRows, err := db.QueryContext(context.Background(), `SELECT id, content, doc_path, doc_title, section, url, vector FROM chunks ORDER BY id`)
		if err != nil {
			return info, loaded, fmt.Errorf("read chunks: %w", err)
		}
		for chunkRows.Next() {
			var (
				cid                                 int64
				content, docPath, title, section, u sql.NullString
				raw                                 []byte
			)
			if err := chunkRows.Scan(&cid, &content, &docPath, &title, &section, &u, &raw); err != nil {
				_ = chunkRows.Close()
				return info, loaded, err
			}
			if firstLen < 0 {
				firstLen = len(raw)
			} else if len(raw) != firstLen {
				_ = chunkRows.Close()
				return info, loaded, fmt.Errorf("chunks vectors have inconsistent dimensions")
			}
			if len(raw)%4 != 0 {
				_ = chunkRows.Close()
				return info, loaded, fmt.Errorf("chunks vector byte length %d is not a multiple of 4", len(raw))
			}
			loaded.Chunks = append(loaded.Chunks, DocChunk{
				ID:       int(cid),
				Content:  content.String,
				DocPath:  docPath.String,
				DocTitle: title.String,
				Section:  section.String,
				URL:      u.String,
			})
			vectorsBytes = append(vectorsBytes, raw)
			count++
		}
		if err := chunkRows.Err(); err != nil {
			_ = chunkRows.Close()
			return info, loaded, err
		}
		_ = chunkRows.Close()
	} else {
		chunkRows, err := db.QueryContext(context.Background(), `SELECT vector FROM chunks ORDER BY id`)
		if err != nil {
			return info, loaded, fmt.Errorf("read chunks: %w", err)
		}
		for chunkRows.Next() {
			var raw []byte
			if err := chunkRows.Scan(&raw); err != nil {
				_ = chunkRows.Close()
				return info, loaded, err
			}
			if firstLen < 0 {
				firstLen = len(raw)
			} else if len(raw) != firstLen {
				_ = chunkRows.Close()
				return info, loaded, fmt.Errorf("chunks vectors have inconsistent dimensions")
			}
			if len(raw)%4 != 0 {
				_ = chunkRows.Close()
				return info, loaded, fmt.Errorf("chunks vector byte length %d is not a multiple of 4", len(raw))
			}
			count++
		}
		if err := chunkRows.Err(); err != nil {
			_ = chunkRows.Close()
			return info, loaded, err
		}
		_ = chunkRows.Close()
	}
	info.ChunkCount = count
	if info.Dim == 0 && count > 0 && firstLen >= 0 {
		info.Dim = firstLen / 4
	}

	loaded.EmbeddingModel = cloneString(info.EmbeddingModel)
	loaded.BuildTime = cloneString(info.BuildTime)
	loaded.Dim = info.Dim
	loaded.ChunkCount = count
	for pos, c := range loaded.Chunks {
		loaded.positions[c.ID] = pos
	}
	if withChunks && count > 0 && firstLen >= 0 {
		vecLen := firstLen / 4
		loaded.vecLen = vecLen
		loaded.matrix = make([]float32, count*vecLen)
		for row, raw := range vectorsBytes {
			base := row * vecLen
			var norm float64
			for j := range vecLen {
				bits := binary.LittleEndian.Uint32(raw[j*4 : j*4+4])
				v := math.Float32frombits(bits)
				loaded.matrix[base+j] = v
				norm += float64(v) * float64(v)
			}
			// 零向量保持零（归一化除数取 1，与上游 norms[norms==0]=1 一致）。
			if norm > 0 {
				norm = math.Sqrt(norm)
				for j := range vecLen {
					loaded.matrix[base+j] = float32(float64(loaded.matrix[base+j]) / norm)
				}
			}
		}
	}
	return info, loaded, nil
}

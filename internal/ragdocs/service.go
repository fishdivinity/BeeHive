package ragdocs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/pathutil"
)

const (
	maxHashDownloadBytes  = 64 << 10
	maxIndexDownloadBytes = 64 << 20
	maxLoadedIndexBytes   = 64 << 20
)

var indexFiles = [2]string{"docs-index.zh.sqlite", "docs-index.en.sqlite"}

const hashFilename = "docs-index.hash"

// FetchFunc 下载指定文件名的字节（测试注入）。
type FetchFunc func(ctx context.Context, filename string) ([]byte, error)

// Options 构造 DocsRefresh 服务。
type Options struct {
	CacheDir       string
	BundledDir     string
	EmbeddingModel string
	SourceURL      string
	Timeout        time.Duration
	Fetch          FetchFunc
	HTTPClient     *http.Client
	Now            func() time.Time
	Logger         *slog.Logger
	Interval       time.Duration
}

// Service 是 DocsRefreshService 的 Go 等价物。
type Service struct {
	cacheDir       string
	bundledDir     string
	embeddingModel string
	sourceURL      string
	timeout        time.Duration
	fetchOverride  FetchFunc
	httpClient     *http.Client
	now            func() time.Time
	logger         *slog.Logger
	interval       time.Duration

	refreshMu sync.Mutex
	statusMu  sync.Mutex
	status    Status
	active    map[string]IndexInfo

	// indexMu 保护按代际缓存的检索索引；Refresh 成功会清空缓存并递增 generation。
	indexMu    sync.Mutex
	generation uint64
	loaded     map[string]cachedIndex
}

type cachedIndex struct {
	generation uint64
	index      *LoadedIndex
	bytes      int64
}

// FromConfig 用进程配置构造真实服务（main / NewAdmin 默认路径）。
// bundled 索引默认取容器镜像的 /app/data；缺失时降级为空索引。
func FromConfig(cfg *config.Config, now func() time.Time, logger ...*slog.Logger) (*Service, error) {
	if cfg == nil {
		return nil, fmt.Errorf("ragdocs: missing config")
	}
	if now == nil {
		now = time.Now
	}
	timeout := time.Duration(cfg.RAGIndexRefreshTimeout * float64(time.Second))
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cacheDir := pathutil.ExpandHome(strings.TrimSpace(cfg.RAGIndexCacheDir))
	if cacheDir == "" {
		cacheDir = "./data/rag-index"
	}
	var log *slog.Logger
	if len(logger) > 0 && logger[0] != nil {
		log = logger[0]
	} else {
		log = loggingring.Named(slog.Default(), loggingring.NameDocsRefresh)
	}
	return New(Options{
		CacheDir:       cacheDir,
		BundledDir:     "/app/data",
		EmbeddingModel: cfg.EmbeddingModel,
		SourceURL:      cfg.RAGIndexSourceURL,
		Timeout:        timeout,
		Now:            now,
		Logger:         log,
		Interval:       time.Duration(cfg.RAGIndexRefreshIntervalSec) * time.Second,
	})
}

// New 构造服务并执行启动加载/校验（cache 不完整/非法 → 回退 bundled，source 只会是合法两值）。
func New(opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = loggingring.Named(slog.Default(), loggingring.NameDocsRefresh)
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{
			Timeout: opts.Timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	s := &Service{
		cacheDir:       pathutil.ExpandHome(strings.TrimSpace(opts.CacheDir)),
		bundledDir:     pathutil.ExpandHome(strings.TrimSpace(opts.BundledDir)),
		embeddingModel: opts.EmbeddingModel,
		sourceURL:      strings.TrimRight(opts.SourceURL, "/"),
		timeout:        opts.Timeout,
		fetchOverride:  opts.Fetch,
		httpClient:     opts.HTTPClient,
		now:            opts.Now,
		logger:         opts.Logger,
		interval:       opts.Interval,
		active:         map[string]IndexInfo{},
		loaded:         map[string]cachedIndex{},
	}

	// bundled 是默认基线；缺失的索引文件按空索引处理。
	active := make(map[string]IndexInfo, 2)
	for _, filename := range indexFiles {
		lang := langForFilename(filename)
		info, err := loadSQLiteIndex(filepath.Join(s.bundledDir, filename), lang)
		if err != nil {
			s.logger.Warn("failed to load bundled RAG docs index", "lang", lang, "error", err)
			info = IndexInfo{Language: lang, Path: filepath.Join(s.bundledDir, filename)}
		}
		active[lang] = info
	}
	source := "bundled-image"
	var corpusHash *string
	if s.hasCompleteCache() {
		indexes, err := s.loadValidatedIndexes(s.cacheDir)
		if err == nil {
			hash, herr := s.readCachedHash()
			if herr == nil {
				active = indexes
				source = "runtime-cache"
				corpusHash = &hash
			} else {
				s.logger.Warn("ignoring invalid persisted RAG cache", "error", herr)
			}
		} else {
			s.logger.Warn("ignoring invalid persisted RAG cache", "error", err)
		}
	}
	s.active = active
	s.status = s.statusForIndexes(active, corpusHash, source, nil, nil, nil, nil)
	return s, nil
}

func langForFilename(filename string) string {
	if strings.Contains(filename, ".zh.") {
		return "zh"
	}
	return "en"
}

func (s *Service) hasCompleteCache() bool {
	if s.cacheDir == "" {
		return false
	}
	for _, name := range []string{indexFiles[0], indexFiles[1], hashFilename} {
		if _, err := os.Stat(filepath.Join(s.cacheDir, name)); err != nil {
			return false
		}
	}
	return true
}

func pyReprPtr(p *string) string {
	if p == nil {
		return "None"
	}
	return fmt.Sprintf("'%s'", *p)
}

// loadValidatedIndexes 对齐上游 _load_indexes：加载双语、校验非空/模型一致/dim>0。
func (s *Service) loadValidatedIndexes(dir string) (map[string]IndexInfo, error) {
	out := make(map[string]IndexInfo, 2)
	for _, filename := range indexFiles {
		lang := langForFilename(filename)
		info, err := loadSQLiteIndex(filepath.Join(dir, filename), lang)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filename, err)
		}
		if info.ChunkCount == 0 {
			return nil, fmt.Errorf("%s has no chunks", filename)
		}
		if info.EmbeddingModel == nil || *info.EmbeddingModel != s.embeddingModel {
			return nil, fmt.Errorf("%s model=%s does not match runtime model='%s'",
				filename, pyReprPtr(info.EmbeddingModel), s.embeddingModel)
		}
		if info.Dim <= 0 {
			return nil, fmt.Errorf("%s has invalid vector dimension", filename)
		}
		out[lang] = info
	}
	return out, nil
}

func (s *Service) readCachedHash() (string, error) {
	raw, err := os.ReadFile(filepath.Join(s.cacheDir, hashFilename))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func (s *Service) statusForIndexes(indexes map[string]IndexInfo, corpusHash *string, source string,
	checkedAt, updatedAt, remoteHash *string, isLatest *bool,
) Status {
	langs := Languages{}
	if info, ok := indexes["zh"]; ok {
		langs.Zh = LanguageStatus{BuildTime: cloneString(info.BuildTime), ChunkCount: info.ChunkCount, Dim: info.Dim}
	}
	if info, ok := indexes["en"]; ok {
		langs.En = LanguageStatus{BuildTime: cloneString(info.BuildTime), ChunkCount: info.ChunkCount, Dim: info.Dim}
	}
	model := s.embeddingModel
	return Status{
		Source:           source,
		CorpusHash:       cloneString(corpusHash),
		EmbeddingModel:   &model,
		Languages:        langs,
		LastCheckedAt:    cloneString(checkedAt),
		LastUpdatedAt:    cloneString(updatedAt),
		LastError:        nil,
		RemoteCorpusHash: cloneString(remoteHash),
		IsLatest:         cloneBool(isLatest),
	}
}

func cloneBool(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (s *Service) nowText() string { return httpx.FormatTime(s.now()) }

func truncRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

// Status 返回当前状态深拷贝，不触发网络。
func (s *Service) Status(ctx context.Context) (Status, error) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	return cloneStatus(s.status), nil
}

// CheckLatest 只 GET docs-index.hash 并更新检查结果；失败也返回状态（200）。
func (s *Service) CheckLatest(ctx context.Context) (Status, error) {
	checkedAt := s.nowText()
	remote, err := s.fetchRemoteHash(ctx)
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	st := s.status
	st.LastCheckedAt = &checkedAt
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("rag docs latest-version check failed", "error", err)
		}
		msg := truncRunes(err.Error(), 300)
		st.LastError = &msg
		st.RemoteCorpusHash = nil
		st.IsLatest = nil
		s.status = st
		return cloneStatus(st), nil
	}
	st.LastError = nil
	st.RemoteCorpusHash = &remote
	latest := st.CorpusHash != nil && *st.CorpusHash != "" && *st.CorpusHash == remote
	st.IsLatest = &latest
	s.status = st
	return cloneStatus(st), nil
}

// fetchRemoteHash 取远端 hash：非 2xx / 重定向 / 非法 UTF-8 / 空值都报错。
func (s *Service) fetchRemoteHash(ctx context.Context) (string, error) {
	raw, err := s.fetch(ctx, hashFilename)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("'utf-8' codec can't decode docs-index.hash")
	}
	remote := strings.TrimSpace(string(raw))
	if remote == "" {
		return "", fmt.Errorf("remote docs-index.hash is empty")
	}
	return remote, nil
}

func (s *Service) fetch(ctx context.Context, filename string) ([]byte, error) {
	limit := downloadLimit(filename)
	if s.fetchOverride != nil {
		raw, err := s.fetchOverride(ctx, filename)
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) > limit {
			return nil, fmt.Errorf("%s exceeds download limit (%d bytes)", filename, limit)
		}
		return raw, nil
	}
	if s.sourceURL == "" {
		return nil, fmt.Errorf("RAG_INDEX_SOURCE_URL is empty")
	}
	fetchCtx := ctx
	var cancel context.CancelFunc
	if s.timeout > 0 {
		fetchCtx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, s.sourceURL+"/"+filename, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d while fetching %s", resp.StatusCode, filename)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%s exceeds download limit (%d bytes)", filename, limit)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s exceeds download limit (%d bytes)", filename, limit)
	}
	return raw, nil
}

func downloadLimit(filename string) int64 {
	if filename == hashFilename {
		return maxHashDownloadBytes
	}
	return maxIndexDownloadBytes
}

// Index 返回当前活动索引的可检索形态（按 lang 归一化为 zh/en）。
// 缓存按代际失效：Refresh 成功替换活动索引后下次读取重新加载磁盘文件。
func (s *Service) Index(ctx context.Context, lang string) (*LoadedIndex, error) {
	key := NormalizeLang(lang)
	s.statusMu.Lock()
	info, ok := s.active[key]
	generation := s.generation
	s.statusMu.Unlock()
	if !ok {
		return &LoadedIndex{Lang: key, positions: map[int]int{}}, nil
	}

	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if cached, exists := s.loaded[key]; exists && cached.generation == generation && cached.index != nil {
		return cached.index, nil
	}
	_, loaded, err := loadIndexFile(info.Path, key, true)
	if err != nil {
		return nil, err
	}
	size := approxLoadedIndexBytes(loaded)
	if size <= maxLoadedIndexBytes {
		for existingKey, existing := range s.loaded {
			if existing.generation != generation {
				delete(s.loaded, existingKey)
			}
		}
		// 两个语言索引合计超过预算时只保留当前语言，避免在 1 GiB 设备常驻两份全量索引。
		for existingKey, existing := range s.loaded {
			if existingKey != key && size+existing.bytes > maxLoadedIndexBytes {
				delete(s.loaded, existingKey)
			}
		}
		s.loaded[key] = cachedIndex{generation: generation, index: loaded, bytes: size}
	}
	return loaded, nil
}

func approxLoadedIndexBytes(index *LoadedIndex) int64 {
	if index == nil {
		return 0
	}
	total := int64(len(index.matrix)*4) + int64(len(index.Chunks))*160
	for _, chunk := range index.Chunks {
		total += int64(len(chunk.Content) + len(chunk.DocPath) + len(chunk.DocTitle) + len(chunk.Section) + len(chunk.URL))
	}
	return total
}

// Search 在活动索引上做纯向量检索。
func (s *Service) Search(ctx context.Context, lang string, queryVector []float64, k int) ([]RetrievedChunk, error) {
	idx, err := s.Index(ctx, lang)
	if err != nil {
		return nil, err
	}
	return idx.Search(queryVector, k), nil
}

// HybridSearch 在活动索引上做向量 + FTS5 混合检索（RRF）。
func (s *Service) HybridSearch(ctx context.Context, lang, query string, queryVector []float64, k int) ([]RetrievedChunk, error) {
	idx, err := s.Index(ctx, lang)
	if err != nil {
		return nil, err
	}
	return idx.HybridSearch(query, queryVector, k, defaultHybridVectorK, defaultHybridKeywordK), nil
}

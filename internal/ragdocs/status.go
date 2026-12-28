// Package ragdocs 实现上游 DocsRefreshService 的等价能力：加载/校验双语 RAG
// 文档索引（bundled 镜像与 runtime 缓存）、远端 hash 检查、下载原子替换缓存
// 与周期刷新。AI 检索域后续复用同一 Service 的活动索引元数据。
package ragdocs

// LanguageStatus 对齐上游 DocsLanguageStatus。
type LanguageStatus struct {
	BuildTime  *string `json:"build_time"`
	ChunkCount int     `json:"chunk_count"`
	Dim        int     `json:"dim"`
}

// Languages 固定 zh/en 两项，字段顺序与上游 dict 插入顺序一致。
type Languages struct {
	Zh LanguageStatus `json:"zh"`
	En LanguageStatus `json:"en"`
}

// Status 对齐上游 DocsIndexStatus.as_dict() 的 9 个键。
type Status struct {
	Source           string    `json:"source"`
	CorpusHash       *string   `json:"corpus_hash"`
	EmbeddingModel   *string   `json:"embedding_model"`
	Languages        Languages `json:"languages"`
	LastCheckedAt    *string   `json:"last_checked_at"`
	LastUpdatedAt    *string   `json:"last_updated_at"`
	LastError        *string   `json:"last_error"`
	RemoteCorpusHash *string   `json:"remote_corpus_hash"`
	IsLatest         *bool     `json:"is_latest"`
}

// IndexInfo 是活动索引的元数据（未来 AI 检索域从此加载 chunks/vectors）。
type IndexInfo struct {
	Language       string
	Path           string
	BuildTime      *string
	ChunkCount     int
	Dim            int
	EmbeddingModel *string
}

func cloneStatus(st Status) Status {
	cp := st
	cp.CorpusHash = cloneString(st.CorpusHash)
	cp.EmbeddingModel = cloneString(st.EmbeddingModel)
	cp.LastCheckedAt = cloneString(st.LastCheckedAt)
	cp.LastUpdatedAt = cloneString(st.LastUpdatedAt)
	cp.LastError = cloneString(st.LastError)
	cp.RemoteCorpusHash = cloneString(st.RemoteCorpusHash)
	if st.IsLatest != nil {
		v := *st.IsLatest
		cp.IsLatest = &v
	}
	cp.Languages.Zh.BuildTime = cloneString(st.Languages.Zh.BuildTime)
	cp.Languages.En.BuildTime = cloneString(st.Languages.En.BuildTime)
	return cp
}

func cloneString(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIndexInfo(in IndexInfo) IndexInfo {
	in.BuildTime = cloneString(in.BuildTime)
	in.EmbeddingModel = cloneString(in.EmbeddingModel)
	return in
}

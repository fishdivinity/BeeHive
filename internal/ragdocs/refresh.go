package ragdocs

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Refresh 对齐上游 async refresh()：先比远端 hash，相同只更新检查状态；不同则
// 下载双语→校验→临时文件 rename 持久化→替换活动索引；任意失败保留旧活动状态
// 与旧 cache 文件，仅更新 last_checked/remote_hash/is_latest/last_error。
func (s *Service) Refresh(ctx context.Context) (Status, error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	checkedAt := s.nowText()
	remote, err := s.fetchRemoteHash(ctx)
	if err != nil {
		return s.finishRefreshError(err, checkedAt, nil), nil
	}
	s.statusMu.Lock()
	corpus := cloneString(s.status.CorpusHash)
	s.statusMu.Unlock()
	if corpus != nil && *corpus == remote {
		s.statusMu.Lock()
		st := s.status
		st.LastCheckedAt = &checkedAt
		st.RemoteCorpusHash = &remote
		st.IsLatest = new(true)
		st.LastError = nil
		s.status = st
		s.statusMu.Unlock()
		return s.Status(ctx)
	}

	tmpDir, indexes, err := s.downloadAndValidate(ctx)
	if err != nil {
		return s.finishRefreshError(err, checkedAt, &remote), nil
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := s.persist(tmpDir, remote); err != nil {
		return s.finishRefreshError(err, checkedAt, &remote), nil
	}
	for lang, info := range indexes {
		info.Path = filepath.Join(s.cacheDir, filenameForLang(lang))
		indexes[lang] = info
	}
	s.statusMu.Lock()
	st := s.statusForIndexes(indexes, &remote, "runtime-cache", &checkedAt, &checkedAt, &remote, new(true))
	s.active = indexes
	s.generation++
	s.indexMu.Lock()
	s.loaded = map[string]cachedIndex{}
	s.indexMu.Unlock()
	s.status = st
	s.statusMu.Unlock()
	return s.Status(ctx)
}

func filenameForLang(lang string) string {
	if lang == "zh" {
		return indexFiles[0]
	}
	return indexFiles[1]
}

func (s *Service) finishRefreshError(err error, checkedAt string, remote *string) Status {
	if s.logger != nil {
		s.logger.Warn("rag docs refresh failed", "error", err)
	}
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	st := s.status
	st.LastCheckedAt = &checkedAt
	msg := truncRunes(err.Error(), 300)
	st.LastError = &msg
	if remote != nil {
		st.RemoteCorpusHash = cloneString(remote)
		st.IsLatest = new(false)
	} else {
		st.RemoteCorpusHash = nil
		st.IsLatest = nil
	}
	s.status = st
	return cloneStatus(st)
}

// downloadAndValidate 在 cache_dir.parent 的临时目录逐个下载 zh→en 并校验。
// 文件直接落盘，不在内存中同时保留两份索引字节；调用方负责清理 tmpDir。
func (s *Service) downloadAndValidate(ctx context.Context) (string, map[string]IndexInfo, error) {
	if s.cacheDir == "" {
		return "", nil, fmt.Errorf("RAG_INDEX_CACHE_DIR is empty")
	}
	parent := filepath.Dir(s.cacheDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp(parent, "rag-index-")
	if err != nil {
		return "", nil, err
	}
	for _, filename := range indexFiles {
		raw, err := s.fetch(ctx, filename)
		if err != nil {
			_ = os.RemoveAll(tmp)
			return "", nil, err
		}
		if err := os.WriteFile(filepath.Join(tmp, filename), raw, 0o644); err != nil {
			_ = os.RemoveAll(tmp)
			return "", nil, err
		}
	}
	indexes, err := s.loadValidatedIndexes(tmp)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return "", nil, err
	}
	return tmp, indexes, nil
}

// persist 从已校验的临时目录逐文件复制到 .tmp 后 rename；hash 内容为 remote + "\n"。
func (s *Service) persist(srcDir, remoteHash string) error {
	if err := os.MkdirAll(s.cacheDir, 0o755); err != nil {
		return err
	}
	for _, filename := range indexFiles {
		tmp := filepath.Join(s.cacheDir, "."+filename+".tmp")
		if err := copyIndexFile(filepath.Join(srcDir, filename), tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, filepath.Join(s.cacheDir, filename)); err != nil {
			return err
		}
	}
	hashTmp := filepath.Join(s.cacheDir, "."+hashFilename+".tmp")
	if err := os.WriteFile(hashTmp, []byte(remoteHash+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(hashTmp, filepath.Join(s.cacheDir, hashFilename))
}

func copyIndexFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// ActiveIndexes 返回当前活动索引元数据深拷贝（后续 AI 检索域共享）。
func (s *Service) ActiveIndexes() map[string]IndexInfo {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	out := make(map[string]IndexInfo, len(s.active))
	for k, v := range s.active {
		out[k] = cloneIndexInfo(v)
	}
	return out
}

// StartBackground 启动上游同款周期刷新：interval<=0 不启动；否则立即 refresh
// 一次后按 interval 重复，ctx 取消时退出。
func (s *Service) StartBackground(ctx context.Context) {
	if s.interval <= 0 {
		return
	}
	go func() {
		_, _ = s.Refresh(ctx)
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = s.Refresh(ctx)
			}
		}
	}()
}

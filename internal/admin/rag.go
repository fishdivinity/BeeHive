package admin

import (
	"context"

	"github.com/fishdivinity/beehive/internal/ragdocs"
)

// RAGStatus 对齐上游 DocsIndexStatus.as_dict() 的 9 个键（权威类型在 ragdocs）。
type RAGStatus = ragdocs.Status

// RAGService 是 /admin/rag/* 的注入接口；默认实现为 ragdocs.Service。
type RAGService interface {
	Status(ctx context.Context) (RAGStatus, error)
	CheckLatest(ctx context.Context) (RAGStatus, error)
	Refresh(ctx context.Context) (RAGStatus, error)
}

// RAGStatus 返回当前 RAG 状态（checkLatest 时只检查远端 hash）。
func (s *Service) RAGStatus(ctx context.Context, checkLatest bool) (RAGStatus, error) {
	if checkLatest {
		return s.rag.CheckLatest(ctx)
	}
	return s.rag.Status(ctx)
}

// RAGRefresh 触发一次检查/刷新并返回状态。
func (s *Service) RAGRefresh(ctx context.Context) (RAGStatus, error) {
	return s.rag.Refresh(ctx)
}

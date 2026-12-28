package app

import (
	"context"
	"errors"
	"fmt"
)

// Stage 是流水线上的一步。
//
// Name 会进错误链：出错时必须能指出是哪一步，否则长流水线里「某处失败」无法定位。
type Stage[T any] struct {
	Name string
	Do   func(ctx context.Context, in T) (T, error)
}

// Run 顺序执行 stages：出错即停、取消即停、错误带步骤名。
//
// 骨架只固定三件事：顺序、取消、错误归属。每一步做什么、要不要合并或拆分数据，
// 全部由调用方在构造时决定。出错时返回**最后一个成功的值**，由调用方决定丢弃还是保留。
// 空 stages 是恒等操作。
func Run[T any](ctx context.Context, in T, stages ...Stage[T]) (T, error) {
	for _, stage := range stages {
		if stage.Name == "" {
			return in, errors.New("app: 流水线有步骤未命名")
		}
		if stage.Do == nil {
			return in, fmt.Errorf("app: 步骤 %s 没有实现", stage.Name)
		}
		if err := ctx.Err(); err != nil {
			return in, fmt.Errorf("app: 步骤 %s 之前已取消: %w", stage.Name, err)
		}
		out, err := stage.Do(ctx, in)
		if err != nil {
			return in, fmt.Errorf("app: 步骤 %s: %w", stage.Name, err)
		}
		in = out
	}
	return in, nil
}

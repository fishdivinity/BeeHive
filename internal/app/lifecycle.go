package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// Component 是启动期的一个部件。
//
// 接口只有两个方法，且定义在**使用方**（本包）：实现方（store、realtime、scheduler）
// 不需要知道谁在编排它们；换实现不影响调用方，这是绞杀者迁移里最窄的那条缝。
type Component interface {
	Name() string
	Start(ctx context.Context) error
	Close(ctx context.Context) error
}

// Group 是已启动部件的集合，关闭时逆序。
type Group struct {
	started []Component
}

// Start 按注册顺序启动 components。
//
// 任一部件启动失败时，已启动的部分按逆序关闭后再返回错误：半启动的进程比没启动更危险
// （端口占了、文件锁住了，重试只会继续失败）。关闭阶段的错误与启动错误合并返回。
func Start(ctx context.Context, components ...Component) (*Group, error) {
	group := &Group{}
	for _, component := range components {
		if component == nil {
			closeErr := group.closeAll(ctx)
			return nil, errors.Join(errors.New("app: 部件为空"), closeErr)
		}
		if err := component.Start(ctx); err != nil {
			closeErr := group.closeAll(ctx)
			return nil, errors.Join(
				fmt.Errorf("app: 部件 %s 启动失败: %w", component.Name(), err),
				closeErr,
			)
		}
		group.started = append(group.started, component)
	}
	return group, nil
}

// Close 逆序关闭全部部件。
//
// 每个部件都会尝试关闭：前一个关不掉不能成为后一个泄漏的理由；错误合并返回。
func (g *Group) Close(ctx context.Context) error {
	if g == nil {
		return nil
	}
	return g.closeAll(ctx)
}

func (g *Group) closeAll(ctx context.Context) error {
	var errs []error
	for _, component := range slices.Backward(g.started) {
		if err := component.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("app: 部件 %s 关闭失败: %w", component.Name(), err))
		}
	}
	g.started = nil
	return errors.Join(errs...)
}

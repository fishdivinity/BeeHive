package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestRunOrderAndCarry(t *testing.T) {
	var seen []string
	stages := []Stage[string]{
		{Name: "trim", Do: func(_ context.Context, in string) (string, error) {
			seen = append(seen, "trim")
			return strings.TrimSpace(in), nil
		}},
		{Name: "upper", Do: func(_ context.Context, in string) (string, error) {
			seen = append(seen, "upper")
			return strings.ToUpper(in), nil
		}},
	}
	out, err := Run(context.Background(), "  hive  ", stages...)
	if err != nil {
		t.Fatalf("Run 返回错误：%v", err)
	}
	if out != "HIVE" {
		t.Fatalf("输出 = %q，期望 HIVE", out)
	}
	if strings.Join(seen, ",") != "trim,upper" {
		t.Fatalf("执行顺序 = %v，期望 trim,upper", seen)
	}
}

func TestRunStopsAtFirstError(t *testing.T) {
	boom := errors.New("boom")
	reached := false
	stages := []Stage[int]{
		{Name: "加一", Do: func(_ context.Context, in int) (int, error) { return in + 1, nil }},
		{Name: "失败", Do: func(_ context.Context, _ int) (int, error) { return 0, boom }},
		{Name: "不该到这里", Do: func(_ context.Context, in int) (int, error) {
			reached = true
			return in, nil
		}},
	}
	out, err := Run(context.Background(), 1, stages...)
	if !errors.Is(err, boom) {
		t.Fatalf("错误没有保留原始原因：%v", err)
	}
	if !strings.Contains(err.Error(), "失败") {
		t.Fatalf("错误没有指出步骤名：%v", err)
	}
	if reached {
		t.Fatal("出错后仍然执行了后续步骤")
	}
	if out != 2 {
		t.Fatalf("出错时返回 %d，期望最后一个成功的值 2", out)
	}
}

func TestRunHonoursCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ran := false
	stages := []Stage[int]{{Name: "不该跑", Do: func(_ context.Context, in int) (int, error) {
		ran = true
		return in, nil
	}}}
	if _, err := Run(ctx, 0, stages...); !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v，期望 context.Canceled", err)
	}
	if ran {
		t.Fatal("已取消仍执行了步骤")
	}
}

func TestRunRejectsMalformedStage(t *testing.T) {
	if _, err := Run(context.Background(), 0, Stage[int]{Do: func(context.Context, int) (int, error) { return 0, nil }}); err == nil {
		t.Fatal("无名步骤没有被拒绝")
	}
	if _, err := Run(context.Background(), 0, Stage[int]{Name: "空"}); err == nil {
		t.Fatal("空实现没有被拒绝")
	}
}

func TestRunEmptyIsIdentity(t *testing.T) {
	out, err := Run(context.Background(), 7)
	if err != nil || out != 7 {
		t.Fatalf("空流水线 = (%d, %v)，期望 (7, nil)", out, err)
	}
}

// fakeComponent 记录启动与关闭顺序，可指定在哪一步失败。
type fakeComponent struct {
	name     string
	log      *[]string
	startErr error
	closeErr error
}

func (f fakeComponent) Name() string { return f.name }

func (f fakeComponent) Start(context.Context) error {
	*f.log = append(*f.log, "start:"+f.name)
	return f.startErr
}

func (f fakeComponent) Close(context.Context) error {
	*f.log = append(*f.log, "close:"+f.name)
	return f.closeErr
}

func TestStartThenCloseReversed(t *testing.T) {
	var log []string
	group, err := Start(context.Background(),
		fakeComponent{name: "a", log: &log},
		fakeComponent{name: "b", log: &log},
	)
	if err != nil {
		t.Fatalf("Start 返回错误：%v", err)
	}
	if err := group.Close(context.Background()); err != nil {
		t.Fatalf("Close 返回错误：%v", err)
	}
	if got := strings.Join(log, ","); got != "start:a,start:b,close:b,close:a" {
		t.Fatalf("顺序 = %s，期望 start:a,start:b,close:b,close:a", got)
	}
}

func TestStartRollsBackOnFailure(t *testing.T) {
	var log []string
	boom := errors.New("起不来")
	_, err := Start(context.Background(),
		fakeComponent{name: "a", log: &log},
		fakeComponent{name: "b", log: &log, startErr: boom},
		fakeComponent{name: "c", log: &log},
	)
	if !errors.Is(err, boom) {
		t.Fatalf("错误没有保留原始原因：%v", err)
	}
	if !strings.Contains(err.Error(), "b") {
		t.Fatalf("错误没有指出部件名：%v", err)
	}
	if got := strings.Join(log, ","); got != "start:a,start:b,close:a" {
		t.Fatalf("顺序 = %s，期望 start:a,start:b,close:a", got)
	}
}

func TestCloseKeepsGoingAfterFailure(t *testing.T) {
	var log []string
	closeBoom := errors.New("关不掉")
	group, err := Start(context.Background(),
		fakeComponent{name: "a", log: &log},
		fakeComponent{name: "b", log: &log, closeErr: closeBoom},
	)
	if err != nil {
		t.Fatalf("Start 返回错误：%v", err)
	}
	err = group.Close(context.Background())
	if !errors.Is(err, closeBoom) {
		t.Fatalf("错误没有保留关闭原因：%v", err)
	}
	if got := strings.Join(log, ","); got != "start:a,start:b,close:b,close:a" {
		t.Fatalf("顺序 = %s，前一个关不掉不应跳过后续", got)
	}
}

func TestStartRejectsNilComponent(t *testing.T) {
	var log []string
	if _, err := Start(context.Background(), fakeComponent{name: "a", log: &log}, nil); err == nil {
		t.Fatal("空部件没有被拒绝")
	}
}

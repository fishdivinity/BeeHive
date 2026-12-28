package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ErrRcloneTimeout 表示子进程超时被 kill。
var ErrRcloneTimeout = errors.New("rclone timed out")

// RcloneError 是 rclone 调用失败。
type RcloneError struct{ Msg string }

func (e *RcloneError) Error() string { return e.Msg }

// ParseLogLine 解析 `--use-json-log` 的 stderr 一行；无 stats 或非法 JSON 返回 nil。
func ParseLogLine(line string) *Progress {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return nil
	}
	stats, ok := ev["stats"].(map[string]any)
	if !ok {
		return nil
	}
	p := &Progress{
		BytesTransferred: int64Field(stats["bytes"]),
		BytesTotal:       int64Field(stats["totalBytes"]),
		Speed:            floatField(stats["speed"]),
		FilesTransferred: int64Field(stats["transfers"]),
		FilesTotal:       int64Field(stats["totalTransfers"]),
	}
	if raw, exists := stats["eta"]; exists {
		switch raw.(type) {
		case float64, int, int64, json.Number:
			v := int64Field(raw)
			p.ETASeconds = &v
		}
	}
	return p
}

func int64Field(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case float32:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
	}
	return 0
}

func floatField(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
	}
	return 0
}

// ProgressPercent 返回进度百分比（0..100）。
func (p Progress) Percent() float64 {
	if p.BytesTotal <= 0 {
		return 0
	}
	pct := float64(p.BytesTransferred) / float64(p.BytesTotal) * 100
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// RcloneRunner 包装 rclone 子进程调用与进度解析。
type RcloneRunner struct {
	Binary             string
	ConfigPath         string
	LogCaptureMaxBytes int
}

// NewRcloneRunner 构造 runner。
func NewRcloneRunner(binary, configPath string) *RcloneRunner {
	if strings.TrimSpace(binary) == "" {
		binary = "rclone"
	}
	return &RcloneRunner{Binary: binary, ConfigPath: configPath, LogCaptureMaxBytes: 1024 * 1024}
}

// Run 执行一条 rclone 命令。返回 (exit_code, captured_log)；启动失败/超时返回 error。
// timeout <= 0 表示不设超时。
func (r *RcloneRunner) Run(ctx context.Context, args []string, onProgress func(Progress), timeout time.Duration) (int, string, error) {
	base := []string{"--config", r.ConfigPath, "--use-json-log", "--stats=2s", "--stats-log-level", "INFO"}
	base = append(base, args...)
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, r.Binary, base...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, "", err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return 0, "", err
	}
	if err := cmd.Start(); err != nil {
		return 0, "", err
	}
	limit := r.LogCaptureMaxBytes
	if limit <= 0 {
		limit = 1024 * 1024
	}
	var (
		mu       sync.Mutex
		captured bytes.Buffer
		readErr  error
	)
	appendLog := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		if captured.Len() >= limit {
			return
		}
		remaining := limit - captured.Len()
		if len(s) > remaining {
			s = s[:remaining]
		}
		captured.WriteString(s)
	}
	var wg sync.WaitGroup
	consume := func(rd io.Reader, isStderr bool) {
		defer wg.Done()
		reader := bufio.NewReader(rd)
		for {
			line, rdErr := reader.ReadString('\n')
			if len(line) > 0 {
				if isStderr {
					if p := ParseLogLine(line); p != nil && onProgress != nil {
						func() {
							defer func() { _ = recover() }()
							onProgress(*p)
						}()
					}
				}
				appendLog(line)
			}
			if rdErr != nil {
				if !errors.Is(rdErr, io.EOF) {
					mu.Lock()
					if readErr == nil {
						readErr = rdErr
					}
					mu.Unlock()
				}
				return
			}
		}
	}
	wg.Add(2)
	go consume(stdout, false)
	go consume(stderr, true)
	// 必须等两个 reader 读完管道（EOF）后再 Wait，否则 Unix 上 Wait 关闭父端管道会丢尾部输出。
	wg.Wait()
	waitErr := cmd.Wait()
	if runCtx.Err() != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return 0, captured.String(), ErrRcloneTimeout
	}
	if waitErr == nil {
		mu.Lock()
		re := readErr
		mu.Unlock()
		if re != nil {
			return 0, captured.String(), re
		}
		return 0, captured.String(), nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
		return exitErr.ExitCode(), captured.String(), nil
	}
	return 0, captured.String(), waitErr
}

// CopyTo 封装 rclone copyto。
func (r *RcloneRunner) CopyTo(ctx context.Context, localPath, remotePath string, onProgress func(Progress), timeout time.Duration) (int, string, error) {
	return r.Run(ctx, []string{"copyto", localPath, remotePath}, onProgress, timeout)
}

// LsJSON 执行 `rclone lsjson <remote> --max-depth N` 并解析 JSON 数组。
func (r *RcloneRunner) LsJSON(ctx context.Context, remote string, maxDepth int) ([]map[string]any, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	runCtx, cancel = context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, r.Binary, "--config", r.ConfigPath, "lsjson", remote, "--max-depth", itoa(maxDepth))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		msg := lastRunes(strings.TrimSpace(stderr.String()), 500)
		if runCtx.Err() != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			msg = "rclone lsjson timed out"
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, &RcloneError{Msg: "rclone lsjson failed: " + msg}
	}
	outText := strings.TrimSpace(stdout.String())
	if outText == "" {
		return []map[string]any{}, nil
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(outText), &out); err != nil {
		return nil, &RcloneError{Msg: "rclone lsjson returned invalid JSON: " + err.Error()}
	}
	return out, nil
}

// DeleteFile 执行 rclone deletefile。
func (r *RcloneRunner) DeleteFile(ctx context.Context, remotePath string) error {
	rc, logText, err := r.Run(ctx, []string{"deletefile", remotePath}, nil, 60*time.Second)
	if err != nil {
		return err
	}
	if rc != 0 {
		msg := lastRunes(strings.TrimSpace(logText), 500)
		if msg == "" {
			msg = "rclone deletefile failed"
		}
		return &RcloneError{Msg: msg}
	}
	return nil
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

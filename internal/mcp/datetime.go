package mcp

import (
	"fmt"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"
)

// formatISO 输出 UTC ISO 8601（与 Python datetime.isoformat() 同形：微秒为 0 时省略小数）。
func formatISO(t time.Time) string {
	u := t.UTC()
	micro := u.Nanosecond() / 1000
	if micro == 0 {
		return u.Format("2006-01-02T15:04:05+00:00")
	}
	return u.Format("2006-01-02T15:04:05.000000+00:00")
}

// parseStoredTime 解析投影/变更表里的时间文本（兼容落盘形态与 ISO 8601）。
func parseStoredTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("empty time")
	}
	if parsed, err := time.Parse("2006-01-02 15:04:05.000000", raw); err == nil {
		return parsed.UTC(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q", raw)
}

// parseISOTime 解析 ISO 日期/时间。返回的时间若带偏移已换算 UTC；naive 时返回 UTC 挂钟字段。
func parseISOTime(raw string) (time.Time, bool, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, false, fmt.Errorf("empty")
	}
	if strings.HasSuffix(value, "Z") || strings.HasSuffix(value, "z") {
		value = value[:len(value)-1] + "+00:00"
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed.UTC(), true, nil
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return parsed, false, nil
		}
	}
	return time.Time{}, false, fmt.Errorf("invalid")
}

// localizeWall 把“墙上时间”定位到 IANA 时区，返回 0/1/2 个 UTC 瞬间。
func localizeWall(wall time.Time, loc *time.Location) []time.Time {
	wallUnix := wall.Unix()
	offsets := map[int]bool{}
	for _, delta := range []time.Duration{-36 * time.Hour, -2 * time.Hour, 0, 2 * time.Hour, 36 * time.Hour} {
		_, off := time.Unix(wallUnix, 0).Add(delta).In(loc).Zone()
		offsets[off] = true
	}
	seen := map[int64]bool{}
	out := make([]time.Time, 0, 2)
	for off := range offsets {
		candidate := time.Unix(wallUnix-int64(off), int64(wall.Nanosecond())).UTC()
		local := candidate.In(loc)
		if local.Year() != wall.Year() || local.Month() != wall.Month() || local.Day() != wall.Day() ||
			local.Hour() != wall.Hour() || local.Minute() != wall.Minute() || local.Second() != wall.Second() ||
			local.Nanosecond() != wall.Nanosecond() {
			continue
		}
		if !seen[candidate.UnixNano()] {
			seen[candidate.UnixNano()] = true
			out = append(out, candidate)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

func (s *Service) loadZone(name string) (*time.Location, error) {
	if strings.TrimSpace(name) == "" {
		name = "UTC"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("Invalid IANA time zone: '%s'", name)
	}
	return loc, nil
}

// zone 对齐上游 query_context.zone：显式参数 > SCHEDULER_TIMEZONE > TZ > UTC。
func (s *Service) zone(timeZone string) (*time.Location, string, error) {
	cfg := s.opts.Config
	name := strings.TrimSpace(timeZone)
	if name == "" && cfg != nil {
		name = strings.TrimSpace(cfg.SchedulerTimezone)
	}
	if name == "" && cfg != nil {
		name = strings.TrimSpace(cfg.CloudTimezone)
	}
	if name == "" {
		name = "UTC"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, name, fmt.Errorf("Invalid IANA time zone: '%s'", name)
	}
	return loc, name, nil
}

// dateBoundary 对齐上游 date_boundary：日期/时间边界转 UTC；end=true 时纯日期取次日零点。
func (s *Service) dateBoundary(value string, end bool, timeZone string) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	parsed, hasOffset, err := parseISOTime(trimmed)
	if err != nil {
		return time.Time{}, ValueError("Invalid date boundary: %s", value)
	}
	if len(trimmed) == 10 && end {
		parsed = parsed.Add(24 * time.Hour)
	}
	if hasOffset {
		return parsed.UTC(), nil
	}
	_, zoneName, zerr := s.zone(timeZone)
	if zerr != nil {
		return time.Time{}, zerr
	}
	loc, err := time.LoadLocation(zoneName)
	if err != nil {
		return time.Time{}, ValueError("Invalid IANA time zone: '%s'", zoneName)
	}
	candidates := localizeWall(parsed, loc)
	if len(candidates) != 1 {
		return time.Time{}, ValueError("Ambiguous or nonexistent query boundary; supply an explicit UTC offset")
	}
	return candidates[0].UTC(), nil
}

// parseTransactionDatetime 对齐上游 datetime_utils.parse_transaction_datetime。
func (s *Service) parseTransactionDatetime(value string, timeZone string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, ValueError("happened_at must be a non-empty ISO date or datetime")
	}
	parsed, hasOffset, err := parseISOTime(value)
	if err != nil {
		return time.Time{}, ValueError("happened_at must be an ISO date or datetime")
	}
	if hasOffset {
		return parsed.UTC(), nil
	}
	cfg := s.opts.Config
	zoneName := ""
	if cfg != nil {
		zoneName = strings.TrimSpace(cfg.SchedulerTimezone)
		if zoneName == "" {
			zoneName = strings.TrimSpace(cfg.CloudTimezone)
		}
	}
	if zoneName == "" {
		zoneName = strings.TrimSpace(timeZone)
	}
	if zoneName == "" {
		return time.Time{}, ValueError("Timezone required for happened_at without an offset. Use an ISO " +
			"timestamp with its actual offset (e.g. +08:00), configure Cloud " +
			"SCHEDULER_TIMEZONE/TZ, or pass time_zone (e.g. Asia/Shanghai) " +
			"after confirming the source timezone. Do not append Z to local time.")
	}
	loc, err := time.LoadLocation(zoneName)
	if err != nil {
		return time.Time{}, ValueError("Invalid IANA time zone: '%s'", zoneName)
	}
	candidates := localizeWall(parsed, loc)
	if len(candidates) != 1 {
		reason := "ambiguous"
		if len(candidates) == 0 {
			reason = "nonexistent"
		}
		return time.Time{}, ValueError("happened_at is %s in %s; provide its actual ISO UTC offset", reason, zoneName)
	}
	return candidates[0].UTC(), nil
}

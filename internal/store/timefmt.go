package store

import "time"

// sqliteTimeLayout 是时间在库里的落盘形态：UTC、无时区后缀、微秒固定 6 位。
//
// 不能带 +00:00：SQLite 没有时间类型，排序与范围比较都按字符串做，
// 带后缀的值与不带后缀的值混在同一列里就排不对；也不能用 RFC 3339 的 Z。
const sqliteTimeLayout = "2006-01-02 15:04:05.000000"

// FormatTime 把时间格式化成落盘形态。
func FormatTime(t time.Time) string { return t.UTC().Format(sqliteTimeLayout) }

// ParseTime 把落盘的字符串按 UTC 解释回来。
func ParseTime(raw string) (time.Time, error) {
	return time.ParseInLocation(sqliteTimeLayout, raw, time.UTC)
}

package httpx

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Metrics 是进程内指标注册表，渲染成 Prometheus 文本。
//
// 不用 prometheus_client 那一套：契约只要求 /metrics 的文本形状，
// 而自建注册表能让"指标名出现在哪里"保持显式。
type Metrics struct {
	mu              sync.Mutex
	counters        map[string]float64
	gauges          map[string]float64
	labeledCounters map[string]map[string]float64
	labeledGauges   map[string]map[string]float64
}

// NewMetrics 建一个空注册表。
func NewMetrics() *Metrics {
	return &Metrics{
		counters:        map[string]float64{},
		gauges:          map[string]float64{},
		labeledCounters: map[string]map[string]float64{},
		labeledGauges:   map[string]map[string]float64{},
	}
}

// Inc 累加一个无标签计数器。
func (m *Metrics) Inc(name string, delta float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[name] += delta
}

// SetGauge 设置一个无标签瞬时值。
func (m *Metrics) SetGauge(name string, value float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gauges[name] = value
}

// IncLabeled 按标签维度累加计数器；同一 name 下展开成多条序列。
func (m *Metrics) IncLabeled(name string, labels map[string]string, delta float64) {
	series := seriesKey(labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.labeledCounters[name] == nil {
		m.labeledCounters[name] = map[string]float64{}
	}
	m.labeledCounters[name][series] += delta
}

// SetGaugeLabeled 按标签维度设置瞬时值。
func (m *Metrics) SetGaugeLabeled(name string, labels map[string]string, value float64) {
	series := seriesKey(labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.labeledGauges[name] == nil {
		m.labeledGauges[name] = map[string]float64{}
	}
	m.labeledGauges[name][series] = value
}

// RenderPrometheus 输出 Prometheus 文本格式。
//
// 名称排序、每个 name 只出一行 # TYPE：采集端按 name 归并，重复 # TYPE 会被判为格式错误。
func (m *Metrics) RenderPrometheus() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out strings.Builder
	for _, name := range sortedKeys(m.counters) {
		fmt.Fprintf(&out, "# TYPE %s counter\n%s %s\n", name, name, formatValue(m.counters[name]))
	}
	for _, name := range sortedKeys(m.gauges) {
		fmt.Fprintf(&out, "# TYPE %s gauge\n%s %s\n", name, name, formatValue(m.gauges[name]))
	}
	for _, name := range sortedKeys2(m.labeledCounters) {
		fmt.Fprintf(&out, "# TYPE %s counter\n", name)
		for _, series := range sortedKeys(m.labeledCounters[name]) {
			fmt.Fprintf(&out, "%s%s %s\n", name, series, formatValue(m.labeledCounters[name][series]))
		}
	}
	for _, name := range sortedKeys2(m.labeledGauges) {
		fmt.Fprintf(&out, "# TYPE %s gauge\n", name)
		for _, series := range sortedKeys(m.labeledGauges[name]) {
			fmt.Fprintf(&out, "%s%s %s\n", name, series, formatValue(m.labeledGauges[name][series]))
		}
	}
	return out.String()
}

// seriesKey 把标签压成 "{a=\"1\",b=\"2\"}"，键排序保证同一组标签只有一个序列键。
func seriesKey(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf(`%s="%s"`, key, labels[key]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// formatValue 用最短可读形式输出数值：整数不带小数尾巴，采集端两种都接受。
func formatValue(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

func sortedKeys(m map[string]float64) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedKeys2(m map[string]map[string]float64) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

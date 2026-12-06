package service

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件实现 round 的 range 解析与加载期校验：把 YAML 里的区间声明换算成
// CompiledRound 的 [Start, End] 闭区间（End == -1 表示「到结尾」），并检查
// 重叠、default 的位置与数量、区间空洞。
//
// 下标一律从 0 起，与 request.output_count 同一把尺子：output_count = 0 对应
// 「请求里还没有任何历史模型输出」的第一次调用。

var (
	rangeSinglePattern = regexp.MustCompile(`^[0-9]+$`)
	rangeSpanPattern   = regexp.MustCompile(`^([0-9]+)-([0-9]+)$`)
	rangeAbovePattern  = regexp.MustCompile(`^>([0-9]+)$`)
	rangeSincePattern  = regexp.MustCompile(`^([0-9]+)-$`)
)

// roundInterval 是一条已分配的区间，用于重叠检测与空洞告警。
type roundInterval struct {
	start int
	end   int // -1 表示到结尾
	index int // round 下标（0 起），仅用于报错定位
}

// parseRoundRange 把 range 文本解析成闭区间。end == -1 表示「到结尾」。
func parseRoundRange(raw string) (start, end int, err error) {
	if raw == "" {
		return 0, 0, fmt.Errorf("range is empty; omit the field to use the sequential position")
	}
	if rangeSinglePattern.MatchString(raw) {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil {
			return 0, 0, fmt.Errorf("invalid range %q: %v", raw, convErr)
		}
		return n, n, nil
	}
	if m := rangeSpanPattern.FindStringSubmatch(raw); m != nil {
		s, convErr := strconv.Atoi(m[1])
		if convErr != nil {
			return 0, 0, fmt.Errorf("invalid range %q: %v", raw, convErr)
		}
		e, convErr := strconv.Atoi(m[2])
		if convErr != nil {
			return 0, 0, fmt.Errorf("invalid range %q: %v", raw, convErr)
		}
		if e < s {
			return 0, 0, fmt.Errorf("invalid range %q: end must not be smaller than start", raw)
		}
		return s, e, nil
	}
	if m := rangeAbovePattern.FindStringSubmatch(raw); m != nil {
		s, convErr := strconv.Atoi(m[1])
		if convErr != nil {
			return 0, 0, fmt.Errorf("invalid range %q: %v", raw, convErr)
		}
		return s + 1, -1, nil
	}
	if m := rangeSincePattern.FindStringSubmatch(raw); m != nil {
		s, convErr := strconv.Atoi(m[1])
		if convErr != nil {
			return 0, 0, fmt.Errorf("invalid range %q: %v", raw, convErr)
		}
		return s, -1, nil
	}
	return 0, 0, fmt.Errorf("invalid range %q: use 3, 3-5, '>5' or '6-'", raw)
}

// intervalsOverlap 判断两个闭区间是否重叠；end == -1 视为正无穷。
func intervalsOverlap(aStart, aEnd, bStart, bEnd int) bool {
	if aEnd != -1 && bStart > aEnd {
		return false
	}
	if bEnd != -1 && aStart > bEnd {
		return false
	}
	return true
}

// assignRoundRanges 为编译结果填充区间，并完成加载期校验：
//   - 区间重叠 ⇒ 报错并指出两条 round；
//   - ">N" 形态必须是最后一条；
//   - default 最多一条、必须最后一条、不与 range 同写；
//   - 无 default 时相邻区间存在空洞 ⇒ WARN（写进 Warnings）。
//
// 省略 range 的 round 按顺位分配：起点 = 上一条「有显式 range」的 round 结束下标 + 1
// （第一条为 0），终点 = 起点。default 不参与顺位。
func assignRoundRanges(file string, doc *yaml.Node, compiled *CompiledScript) error {
	root := utils.Root(doc)
	rounds := compiled.Script.Rounds
	compiled.DefaultRound = -1

	assigned := make([]roundInterval, 0, len(rounds))
	prevEnd := -1
	defaultIndex := -1

	// 先统计 default 的数量：数量错误比位置错误更贴近用户意图，优先报出来。
	firstDefault := -1
	for i := range rounds {
		if !rounds[i].Default {
			continue
		}
		if firstDefault >= 0 {
			return utils.NewPositionError(file, utils.Lookup(utils.Root(doc), "rounds", i, "default"),
				fmt.Sprintf("rounds[%d].default", i),
				fmt.Sprintf("default must be declared at most once; another default already exists at rounds[%d]", firstDefault))
		}
		firstDefault = i
	}

	for i := range rounds {
		round := &rounds[i]
		roundNode := utils.Lookup(root, "rounds", i)
		cr := &compiled.Rounds[i]

		rangePath := fmt.Sprintf("rounds[%d].range", i)
		defaultPath := fmt.Sprintf("rounds[%d].default", i)

		if round.Default {
			if i != len(rounds)-1 {
				return utils.NewPositionError(file, utils.Lookup(roundNode, "default"), defaultPath,
					fmt.Sprintf("default round must be the last round; rounds[%d] follows it", i+1))
			}
			if round.Range != nil {
				return utils.NewPositionError(file, utils.Lookup(roundNode, "range"), rangePath,
					"range and default are mutually exclusive: a default round covers every uncovered position and does not take a range")
			}
			defaultIndex = i
			cr.IsDefault = true
			// default 覆盖「所有未被显式区间认领的位置」，因此区间记为 [0, 到结尾]；
			// 它不参与顺位、不推进 prevEnd，扫描时也由 IsDefault 单独处理。
			cr.Start, cr.End = 0, -1
			continue
		}

		if round.Range == nil {
			start := prevEnd + 1
			cr.Start, cr.End = start, start
			assigned = append(assigned, roundInterval{start: start, end: start, index: i})
			prevEnd = start
			continue
		}

		start, end, err := parseRoundRange(*round.Range)
		if err != nil {
			return utils.NewPositionError(file, utils.Lookup(roundNode, "range"), rangePath, err.Error())
		}
		if end == -1 && i != len(rounds)-1 {
			return utils.NewPositionError(file, utils.Lookup(roundNode, "range"), rangePath,
				fmt.Sprintf("open-ended range %q must be the last round", *round.Range))
		}
		for _, prev := range assigned {
			if intervalsOverlap(prev.start, prev.end, start, end) {
				return utils.NewPositionError(file, utils.Lookup(roundNode, "range"), rangePath,
					fmt.Sprintf("range %q overlaps rounds[%d] (which covers %s)",
						*round.Range, prev.index, formatInterval(prev.start, prev.end)))
			}
		}
		cr.Start, cr.End = start, end
		assigned = append(assigned, roundInterval{start: start, end: end, index: i})
		if end != -1 {
			prevEnd = end
		}
	}

	compiled.DefaultRound = defaultIndex
	compiled.RangeSummary = summarizeIntervals(assigned)
	compiled.Warnings = append(compiled.Warnings, gapWarnings(file, assigned, defaultIndex >= 0)...)
	return nil
}

// formatInterval 把一个区间格式化成人类可读文本，用于报错与摘要。
func formatInterval(start, end int) string {
	if end == -1 {
		return fmt.Sprintf(">= %d", start)
	}
	if start == end {
		return fmt.Sprintf("%d", start)
	}
	return fmt.Sprintf("%d-%d", start, end)
}

// summarizeIntervals 按起点生成区间摘要（如 "0, 1-3, >=4"），用于诊断与报错 details。
func summarizeIntervals(intervals []roundInterval) string {
	if len(intervals) == 0 {
		return ""
	}
	sorted := make([]roundInterval, len(intervals))
	copy(sorted, intervals)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].start < sorted[j].start })
	parts := make([]string, 0, len(sorted))
	for _, item := range sorted {
		parts = append(parts, formatInterval(item.start, item.end))
	}
	return joinStrings(parts, ", ")
}

// joinStrings 是 strings.Join 的薄封装，避免为一次拼接引入额外 import 依赖链。
func joinStrings(parts []string, sep string) string {
	out := ""
	for i, part := range parts {
		if i > 0 {
			out += sep
		}
		out += part
	}
	return out
}

// gapWarnings 找出相邻区间之间的空洞。故意留洞是合法用法，因此只给 WARN；
// 有 default 时空洞由 default 兜底，不再提示。
func gapWarnings(file string, intervals []roundInterval, hasDefault bool) []string {
	if hasDefault || len(intervals) < 2 {
		return nil
	}
	sorted := make([]roundInterval, len(intervals))
	copy(sorted, intervals)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].start < sorted[j].start })
	warnings := make([]string, 0, len(sorted))
	for i := 1; i < len(sorted); i++ {
		prev, cur := sorted[i-1], sorted[i]
		if prev.end == -1 {
			continue
		}
		if cur.start > prev.end+1 {
			warnings = append(warnings, fmt.Sprintf(
				"%s: rounds[%d]: output_count %d..%d is not covered by any round and there is no default round",
				file, cur.index, prev.end+1, cur.start-1))
		}
	}
	return warnings
}

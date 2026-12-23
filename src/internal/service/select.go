package service

import (
	"fmt"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// CandidateResult 是一个 outputs 候选的求值结果（含每个条件的结果）。
type CandidateResult struct {
	Index      int
	Fallback   bool
	Matched    bool
	Conditions []AssertionResult
}

// MatchKind 说明一条 round 是被显式 range 命中，还是由 default 兜底。
type MatchKind string

const (
	// MatchByRange 表示命中了显式声明的区间（含按顺位分配的区间）。
	MatchByRange MatchKind = "range"
	// MatchByDefault 表示没有任何区间覆盖，由 default 轮兜底。
	MatchByDefault MatchKind = "default"
	// MatchByNone 表示既没有区间覆盖也没有 default。
	MatchByNone MatchKind = "unmatched"
	// MatchByInject 表示本请求命中了事件注入队列，未做 round 定位。
	MatchByInject MatchKind = "inject"
)

// LocateRound 按 output_count 定位唯一 round：先扫显式区间，未覆盖时用 default 兜底。
// 不存游标、不按调用次数推进、不循环也不回退。
func LocateRound(script *CompiledScript, outputCount int) (*CompiledRound, MatchKind, *model.FrameworkError) {
	if outputCount < 0 {
		return nil, MatchByNone, roundNotFound(script, outputCount)
	}
	for i := range script.Rounds {
		round := &script.Rounds[i]
		if round.IsDefault {
			continue
		}
		if outputCount >= round.Start && (round.End == -1 || outputCount <= round.End) {
			return round, MatchByRange, nil
		}
	}
	if script.DefaultRound >= 0 && script.DefaultRound < len(script.Rounds) {
		return &script.Rounds[script.DefaultRound], MatchByDefault, nil
	}
	return nil, MatchByNone, roundNotFound(script, outputCount)
}

// runInputAssert 判断本轮是否执行 input.assert：
// every 每次命中都执行；first（默认）只在本轮首项执行，default 轮在 first 下不执行。
func runInputAssert(round *CompiledRound, outputCount int) bool {
	if len(round.InputAssert) == 0 {
		return false
	}
	if round.AssertScope == "every" {
		return true
	}
	if round.IsDefault {
		return false
	}
	return outputCount == round.Start
}

// roundNotFound 构造 mock_round_not_found：错误码与标题保持不变（既有断言依赖），
// 只在 details 里补充区间摘要，便于定位「为什么这一轮没有应答」。
func roundNotFound(script *CompiledScript, outputCount int) *model.FrameworkError {
	ferr := model.NewFrameworkError(model.CodeRoundNotFound,
		fmt.Sprintf("no round for output_count %d (script has %d rounds)", outputCount, len(script.Rounds)))
	ferr.WithDetails("output_count", outputCount)
	ferr.WithDetails("round_count", len(script.Rounds))
	if script.RangeSummary != "" {
		ferr.WithDetails("ranges", script.RangeSummary)
	}
	return ferr
}

// MatchOutput 按 YAML 顺序匹配 outputs：条件列表 AND、取首个匹配项；
// 没有 when 的候选是 fallback。返回已求值的候选结果用于诊断。
func MatchOutput(ctx *model.RequestContext, round *CompiledRound) (*CompiledOutput, []CandidateResult, *model.FrameworkError) {
	results := make([]CandidateResult, 0, len(round.Outputs))
	for i := range round.Outputs {
		candidate := &round.Outputs[i]
		result := CandidateResult{Index: candidate.Index, Fallback: candidate.Fallback,
			Conditions: make([]AssertionResult, 0, len(candidate.When))}
		matched := true
		for _, condition := range candidate.When {
			conditionResult := condition.Evaluate(ctx)
			result.Conditions = append(result.Conditions, conditionResult)
			if conditionResult.EvaluatorError {
				results = append(results, result)
				ferr := model.NewFrameworkError(model.CodeOutputConditionError,
					"output condition evaluation failed")
				ferr.WithDetails("candidates", CandidatesDetails(results))
				return nil, results, ferr
			}
			if !conditionResult.Matched {
				matched = false
				break
			}
		}
		result.Matched = matched
		results = append(results, result)
		if matched {
			return candidate, results, nil
		}
	}
	ferr := model.NewFrameworkError(model.CodeOutputNotFound, "no output candidate matched the request")
	ferr.WithDetails("candidates", CandidatesDetails(results))
	return nil, results, ferr
}

// BaseDetails 汇总 B 阶段错误的公共诊断字段。
// output_count 只在协议解析成功后出现，round_index 只在 round 定位成功后出现，
// request_count 只在已分配后出现——避免把「未知」写成 0 误导验收。
func BaseDetails(ctx *model.RequestContext) map[string]any {
	details := map[string]any{
		"script_id": ctx.ScriptID,
		"protocol":  ctx.Protocol,
	}
	if ctx.Parsed {
		details["output_count"] = ctx.OutputCount
	}
	if ctx.RoundIndex > 0 {
		details["round_index"] = ctx.RoundIndex
	}
	if ctx.RoundDef > 0 {
		details["round_def"] = ctx.RoundDef
	}
	if ctx.MatchedBy != "" {
		details["matched_by"] = ctx.MatchedBy
	}
	if ctx.Count != nil {
		details["request_count"] = *ctx.Count
	}
	return details
}

// AssertionDetails 把一条断言/条件结果转成稳定的 JSON 结构（任意值走 4096 字节预览）。
// key 只放系统 key 名；key 参数（field / path）各自独立成字段，无该参数时不出现。
// default_applied 恒出现：false 也输出 false，避免「没触发」与「没实现」不可区分。
func AssertionDetails(result AssertionResult) map[string]any {
	out := map[string]any{
		"index":           result.Index,
		"scope":           result.Scope,
		"key":             result.Key,
		"op":              result.Op,
		"matched":         result.Matched,
		"default_applied": result.DefaultApplied,
	}
	if result.Field != "" {
		out["field"] = result.Field
	}
	if result.Path != "" {
		out["path"] = result.Path
	}
	if result.Name != "" {
		out["name"] = result.Name
	}
	if result.Reason != "" {
		out["reason"] = result.Reason
	}
	// actual 始终出现：内部 missing 用 null 表示，便于验收区分「缺失」与「值为 null」。
	out["actual"] = utils.Preview(result.Actual)
	if result.HasExpected {
		out["expected"] = utils.Preview(result.Expected)
	}
	return out
}

// CandidatesDetails 把候选求值结果转成 JSON 结构。
func CandidatesDetails(results []CandidateResult) []any {
	out := make([]any, 0, len(results))
	for _, candidate := range results {
		item := map[string]any{
			"index":    candidate.Index,
			"fallback": candidate.Fallback,
			"matched":  candidate.Matched,
		}
		if len(candidate.Conditions) > 0 {
			conditions := make([]any, 0, len(candidate.Conditions))
			for _, condition := range candidate.Conditions {
				conditions = append(conditions, AssertionDetails(condition))
			}
			item["conditions"] = conditions
		}
		out = append(out, item)
	}
	return out
}

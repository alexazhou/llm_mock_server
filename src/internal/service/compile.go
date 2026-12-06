package service

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// CompiledScript 是加载期编译完成的剧本：断言与 when 条件已编译、
// 结构已校验，运行期只读。
type CompiledScript struct {
	Entry *model.Entry
	// Doc 是该剧本的原始 YAML 文档，加载期用于把编译错误定位到行列号。
	Doc    *yaml.Node
	Script *model.Script
	Assert []*CompiledAssertion
	Rounds []CompiledRound

	// DefaultRound 是兜底轮的 Rounds 下标；-1 表示没有声明 default。
	DefaultRound int
	// RangeSummary 是按起点排序的区间摘要（如 "0, 1-3, >=4"），用于诊断与报错 details。
	RangeSummary string
	// Warnings 是加载期产生的告警（区间空洞等）：不影响加载，由入口打印到 stderr。
	Warnings []string
}

// CompiledRound 是一轮输出。Index 是「第几条 round 配置」（1 起），与
// output_count 没有固定关系；Start/End 是该 round 负责的 output_count 闭区间
// （End == -1 表示到结尾）。
type CompiledRound struct {
	Index       int
	Start, End  int
	IsDefault   bool
	InputAssert []*CompiledAssertion
	Outputs     []CompiledOutput
}

// CompiledOutput 是一个 output 候选：Fallback=true 表示没有 when 的无条件项。
type CompiledOutput struct {
	Index    int
	Fallback bool
	When     []*CompiledAssertion
	Output   *model.RoundOutput
	// Effective 是该 output 的有效输出配置（回退链已解析）。
	Effective *EffectiveConfig
	// Steps 是编译后的默认过程或显式 steps。
	Steps []CompiledStep
	// Content / Reasoning 是文本输出声明（nil 表示该字段未配置）。
	Content   *CompiledText
	Reasoning *CompiledText
	// ToolCalls 是工具调用声明，Arguments 已按 JSON 结构编译。
	ToolCalls []CompiledToolCall
	// Error 是协议错误声明（nil 表示正常输出）。
	Error *CompiledError
}

// CompileScript 编译一个剧本的全部断言与条件；失败时返回带文件与节点的错误，
// 保证启动期拒绝同样可定位。doc 为该剧本的原始 YAML 文档。
func CompileScript(entry *model.Entry, doc *yaml.Node) (*CompiledScript, error) {
	script := entry.Script
	root := utils.Root(doc)
	compiled := &CompiledScript{Entry: entry, Doc: doc, Script: script}

	var err error
	compiled.Assert, err = compileAt(entry.AbsPath, utils.Lookup(root, "assert"), "assert", "assert", script.Assert, false)
	if err != nil {
		return nil, err
	}
	for i := range script.Rounds {
		round := &script.Rounds[i]
		roundNode := utils.Lookup(root, "rounds", i)
		cr := CompiledRound{Index: i + 1}
		if round.Input != nil {
			cr.InputAssert, err = compileAt(entry.AbsPath,
				utils.Lookup(roundNode, "input", "assert"),
				fmt.Sprintf("rounds[%d].input.assert", i), "round.input.assert", round.Input.Assert, false)
			if err != nil {
				return nil, err
			}
		}
		if round.Output != nil {
			if len(round.Output.When) > 0 {
				return nil, utils.NewPositionError(entry.AbsPath, utils.Lookup(roundNode, "output", "when"),
					fmt.Sprintf("rounds[%d].output.when", i),
					"when is only allowed on outputs candidates; a single output is unconditional")
			}
			cr.Outputs = []CompiledOutput{{Index: 0, Output: round.Output}}
		} else {
			for j := range round.Outputs {
				out := &round.Outputs[j]
				co := CompiledOutput{Index: j, Fallback: len(out.When) == 0, Output: out}
				if len(out.When) > 0 {
					co.When, err = compileAt(entry.AbsPath,
						utils.Lookup(roundNode, "outputs", j, "when"),
						fmt.Sprintf("rounds[%d].outputs[%d].when", i, j), "when",
						[]model.Assertion(out.When), true)
					if err != nil {
						return nil, err
					}
				}
				cr.Outputs = append(cr.Outputs, co)
			}
		}
		compiled.Rounds = append(compiled.Rounds, cr)
	}
	// 区间分配与校验：range 解析、重叠、default 位置/数量/互斥、空洞告警。
	if err := assignRoundRanges(entry.AbsPath, doc, compiled); err != nil {
		return nil, err
	}
	return compiled, nil
}

// compileAt 把断言编译错误映射到原始 YAML 断言项的位置。
func compileAt(file string, base *yaml.Node, basePath, scopeLabel string, list []model.Assertion, allowCount bool) ([]*CompiledAssertion, error) {
	compiled, err := CompileAssertionList(basePath, list, allowCount)
	if err == nil {
		for _, assertion := range compiled {
			assertion.Scope = scopeLabel
		}
		return compiled, nil
	}
	var ace *AssertionCompileError
	if errors.As(err, &ace) {
		return nil, utils.NewPositionError(file, utils.Lookup(base, ace.Index),
			fmt.Sprintf("%s[%d]", basePath, ace.Index), ace.Message)
	}
	return nil, utils.NewPositionError(file, base, basePath, err.Error())
}

package service

import (
	"context"
	"fmt"
	"time"

	"github.com/alexazhou/llm_mock_server/internal/constants"
	"github.com/alexazhou/llm_mock_server/internal/model"
)

// 本文件是 wait.signal 的执行侧：前导等待（首个 send 之前）在 prepare 之前执行，
// 把 payload 绑成变量；其余等待在写入阶段按 steps 顺序执行。
//
// 之所以要区分「前导」：输出值（content / reasoning / arguments / usage）在
// 首个 send 之前就全部解析完成，只有在此之前到达的 payload 才可能影响本次响应。
// 加载期因此要求带 payload、或 on_timeout 为 abort/error 的 wait.signal 必须位于
// 所有 send 之前（见 validateSignalWaits）。

// WaitedSignalRecord 是一条 wait.signal 的执行记录（capture 的 waited_signal 元素）。
type WaitedSignalRecord struct {
	Name     string `json:"name"`
	WaitedMs int64  `json:"waited_ms"`
	TimedOut bool   `json:"timed_out"`
}

// awaitResult 是一次 signal 等待的结果。
type awaitResult struct {
	payload  any
	timedOut bool
	waited   time.Duration
}

// PreWaitResult 是前导 wait.signal 的执行结果：步骤诊断随 PreparedOutput 带到
// WriteOutput 合并，保证 capture 里的 steps 仍按执行顺序（waited_signal 已经在
// prepare 阶段直接写进 capture）。
type PreWaitResult struct {
	Steps []any
	// Abort 表示前导等待超时且 on_timeout: abort：直接断连，不写任何字节。
	Abort bool
}

// leadingSignalWaits 返回 steps 开头连续 signal 等待的条数。
func leadingSignalWaits(steps []CompiledStep) int {
	count := 0
	for count < len(steps) {
		step := &steps[count]
		if step.Op != OpWait || step.Signal == "" {
			break
		}
		count++
	}
	return count
}

// signalWaitStepEntry 构造一条 signal 等待的步骤诊断（与 recordStep 的字段口径一致）。
func signalWaitStepEntry(step *CompiledStep, result awaitResult, err error) map[string]any {
	entry := map[string]any{
		"index":       step.Index,
		"op":          OpWait,
		"bytes":       0,
		"duration_ms": result.waited.Milliseconds(),
		"signal":      step.Signal,
		"waited_ms":   result.waited.Milliseconds(),
		"timed_out":   result.timedOut,
	}
	switch {
	case err != nil:
		entry["result"] = "error"
		entry["error"] = err.Error()
	default:
		entry["result"] = "ok"
	}
	return entry
}

// prepareOutput 解析输出：先执行前导 wait.signal（payload 变量必须在值解析之前就位），
// 再走 PrepareOutput，并把已执行的等待步骤从写入步骤里摘掉。
// reqCtx 是请求上下文（客户端断开/服务关闭时取消）；cancelled=true 表示它在等待期间结束。
func (e *Executor) prepareOutput(reqCtx context.Context, ctx *model.RequestContext, output *CompiledOutput,
	recorder *requestRecorder,
) (*PreparedOutput, *model.FrameworkError, bool) {
	return e.prepareOutputWithSignals(reqCtx, ctx, e.Signals, output, recorder)
}

// prepareOutputWithSignals 是 prepareOutput 的实现，signals 显式传入便于单元测试注入。
func (e *Executor) prepareOutputWithSignals(reqCtx context.Context, ctx *model.RequestContext, signals *SignalStore,
	output *CompiledOutput, recorder *requestRecorder,
) (*PreparedOutput, *model.FrameworkError, bool) {
	leading := leadingSignalWaits(output.Steps)
	if leading > 0 && signals == nil {
		return nil, prepareFailure("wait.signal requires the signal store, which is not available", ctx), false
	}
	if leading == 0 {
		prepared, ferr := PrepareOutput(ctx, output, e.Loaded.Resolved.MaxOutputBytes)
		if ferr != nil {
			return nil, ferr, false
		}
		prepared.Signals = signals
		return prepared, nil, false
	}

	pre := &PreWaitResult{Steps: make([]any, 0, leading)}
	executed := 0
	for executed < leading {
		step := &output.Steps[executed]
		result, ok := awaitCompiledSignal(reqCtx, signals, step)
		record := WaitedSignalRecord{
			Name: step.Signal, WaitedMs: result.waited.Milliseconds(), TimedOut: result.timedOut,
		}
		if !ok {
			pre.Steps = append(pre.Steps, signalWaitStepEntry(step, result, reqCtx.Err()))
			recorder.appendWaitedSignals([]WaitedSignalRecord{record})
			return nil, nil, true
		}
		pre.Steps = append(pre.Steps, signalWaitStepEntry(step, result, nil))
		recorder.appendWaitedSignals([]WaitedSignalRecord{record})
		executed++
		if result.timedOut {
			switch step.OnTimeout {
			case constants.WaitTimeoutAbort:
				pre.Abort = true
				prepared := &PreparedOutput{
					Protocol: ctx.Protocol,
					Status:   constants.DefaultStatus,
					PreWait:  pre,
				}
				return prepared, nil, false
			case constants.WaitTimeoutError:
				ferr := model.NewFrameworkError(model.CodeWaitTimeout,
					fmt.Sprintf("wait.signal %q timed out after %s", step.Signal, time.Duration(step.Timeout)))
				ferr.WithDetails("signal", step.Signal)
				ferr.WithDetails("timeout_ms", time.Duration(step.Timeout).Milliseconds())
				ferr.WithDetails("on_timeout", constants.WaitTimeoutError)
				return nil, withBase(ferr, ctx), false
			}
		}
		if step.Payload != "" && result.payload != nil {
			// 只有字符串/数字/对象等非 null payload 才绑定：payload 为 null 的语义是
			// 「本次没有值」，引用处走 default 或报错（与 capture 取不到同一口径）。
			if ctx.Vars == nil {
				ctx.Vars = make(map[string]any, 1)
			}
			ctx.Vars[step.Payload] = result.payload
			recorder.setVars(ctx.Vars)
		}
	}

	prepared, ferr := PrepareOutput(ctx, output, e.Loaded.Resolved.MaxOutputBytes)
	if ferr != nil {
		return nil, ferr, false
	}
	prepared.Signals = signals
	prepared.PreWait = pre
	// 前导等待已经执行过，写入阶段从下一条步骤开始。
	prepared.Steps = prepared.Steps[leading:]
	return prepared, nil, false
}

// awaitCompiledSignal 按 step 的 timeout 设置等一个信号。
func awaitCompiledSignal(ctx context.Context, signals *SignalStore, step *CompiledStep) (awaitResult, bool) {
	if signals == nil {
		return awaitResult{}, false
	}
	payload, timedOut, waited, ok := signals.Await(ctx, step.Signal, time.Duration(step.Timeout), step.HasTimeout)
	return awaitResult{payload: payload, timedOut: timedOut, waited: waited}, ok
}

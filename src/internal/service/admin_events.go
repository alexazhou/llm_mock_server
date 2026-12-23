package service

import (
	"encoding/json"

	"github.com/alexazhou/llm_mock_server/internal/model"
)

// 本文件是管理接口里「事件注入」与「测试信号」的业务逻辑：
//
//	POST   /_test/inject.json            {script_id, responses:[output…]} → {script_id, pending}
//	GET    /_test/inject.json            → {queues:{<script_id>:{pending}}}
//	DELETE /_test/inject.json?script_id=… → {script_id, cleared, pending}
//	POST   /_test/signals/{name}.json    {payload} → {name, pending}
//	GET    /_test/signals.json           → {signals:{<name>:{pending}}}
//	DELETE /_test/signals/{name}.json    → {name, cleared, pending}
//	POST   /_test/runtime/reset.json     → {cleared:{…}}
//
// 响应体字段是设计稿没有定稿的部分，口径见交付报告的「文档空白」一节。

// InjectPush 编译并排队一组注入响应（按 responses 顺序 FIFO）。
// 任何一条编译失败或容量超限都整体拒绝：不会部分入队。
func (a *Admin) InjectPush(scriptID string, responses []json.RawMessage) (map[string]any, *model.FrameworkError) {
	if scriptID == "" {
		return nil, model.NewFrameworkError(model.CodeInjectInvalid, "script_id is required")
	}
	if len(responses) == 0 {
		return nil, model.NewFrameworkError(model.CodeInjectInvalid,
			"responses must be a non-empty list of outputs")
	}
	items := make([]*InjectedResponse, 0, len(responses))
	for i, raw := range responses {
		output, ferr := CompileInjectedResponse(a.Loaded, scriptID, i, raw)
		if ferr != nil {
			return nil, ferr
		}
		items = append(items, &InjectedResponse{Output: output, Bytes: len(raw)})
	}
	if ferr := a.Inject.Push(scriptID, items); ferr != nil {
		return nil, ferr
	}
	return map[string]any{"script_id": scriptID, "pending": a.Inject.Pending()[scriptID]}, nil
}

// InjectQueues 返回每个脚本的待消费注入条数。
func (a *Admin) InjectQueues() map[string]any {
	queues := make(map[string]any)
	for scriptID, pending := range a.Inject.Pending() {
		queues[scriptID] = map[string]any{"pending": pending}
	}
	return map[string]any{"queues": queues}
}

// InjectClear 清掉指定脚本的注入队列。
func (a *Admin) InjectClear(scriptID string) (map[string]any, *model.FrameworkError) {
	if scriptID == "" {
		return nil, model.NewFrameworkError(model.CodeInjectInvalid, "script_id is required")
	}
	cleared := a.Inject.Clear(scriptID)
	return map[string]any{"script_id": scriptID, "cleared": cleared, "pending": 0}, nil
}

// SignalPending 返回每个信号名的待消费条数（只有等待者的名字给出 0）。
func (a *Admin) SignalPending() map[string]any {
	signals := make(map[string]any)
	for name, pending := range a.Signals.PendingSignals() {
		signals[name] = map[string]any{"pending": pending}
	}
	return map[string]any{"signals": signals}
}

// RaiseSignal 投递一个信号（payload 可为 nil）。
func (a *Admin) RaiseSignal(name string, payload any) (map[string]any, *model.FrameworkError) {
	pending, ferr := a.Signals.Raise(name, payload)
	if ferr != nil {
		return nil, ferr
	}
	return map[string]any{"name": name, "pending": pending}, nil
}

// ClearSignal 丢弃指定信号名的待消费 payload。
func (a *Admin) ClearSignal(name string) (map[string]any, *model.FrameworkError) {
	cleared, ferr := a.Signals.ClearSignal(name)
	if ferr != nil {
		return nil, ferr
	}
	return map[string]any{"name": name, "cleared": cleared, "pending": 0}, nil
}

// RuntimeReset 清掉进程级的注入队列与待消费信号（在途请求的等待不受影响）。
func (a *Admin) RuntimeReset() map[string]any {
	queues, responses := a.Inject.Reset()
	names, payloads := a.Signals.ResetSignals()
	return map[string]any{"cleared": map[string]any{
		"inject_queues":    queues,
		"inject_responses": responses,
		"signal_names":     names,
		"pending_signals":  payloads,
	}}
}

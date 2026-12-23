package service

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// injectScript 是一个正常的最小剧本：注入队列空时请求落在它上面。
const injectScript = `version: 1
id: inj
rounds:
  - output:
      content: from-round
`

// newInjectExecutor 构建一个带 inj 剧本的执行器与管理接口。
func newInjectExecutor(t *testing.T, serverYAML string) (*Executor, *Admin) {
	t.Helper()
	executor := newExecutor(t, serverYAML, map[string]string{"inj.yaml": injectScript})
	admin := NewAdmin(executor.Loaded, executor.Counters, executor.Capture, executor.Signals, executor.Inject)
	return executor, admin
}

// TestInjectStoreQueueSemantics 锁定 FIFO 出队、注入序号递增与空队列自动移除。
func TestInjectStoreQueueSemantics(t *testing.T) {
	store := NewInjectStore(4, 4, 1024)
	items := []*InjectedResponse{{Bytes: 10}, {Bytes: 10}}
	if ferr := store.Push("inj", items); ferr != nil {
		t.Fatalf("push: %v", ferr)
	}
	if got := store.Pending()["inj"]; got != 2 {
		t.Fatalf("pending = %d, want 2", got)
	}
	first, ok := store.Pop("inj")
	if !ok || first.Index != 0 {
		t.Fatalf("first pop: ok=%v index=%d", ok, first.Index)
	}
	second, ok := store.Pop("inj")
	if !ok || second.Index != 1 {
		t.Fatalf("second pop: ok=%v index=%d", ok, second.Index)
	}
	if _, ok := store.Pop("inj"); ok {
		t.Fatal("empty queue must report ok=false")
	}
	if _, exists := store.Pending()["inj"]; exists {
		t.Fatal("empty queue must be removed from the store")
	}
	// 同一脚本再次 push 时注入序号继续递增，不与上一批混淆。
	if ferr := store.Push("inj", []*InjectedResponse{{Bytes: 10}}); ferr != nil {
		t.Fatalf("re-push: %v", ferr)
	}
	third, _ := store.Pop("inj")
	if third == nil || third.Index != 2 {
		t.Fatalf("index after re-push = %v, want 2", third)
	}
}

// TestInjectStoreLimits 锁定三个容量上限：超限整体拒绝（不部分入队）。
func TestInjectStoreLimits(t *testing.T) {
	t.Run("max_responses_per_queue", func(t *testing.T) {
		store := NewInjectStore(4, 2, 1024)
		ferr := store.Push("inj", []*InjectedResponse{{Bytes: 1}, {Bytes: 1}, {Bytes: 1}})
		if ferr == nil || ferr.Code != model.CodeInjectLimitExceeded {
			t.Fatalf("expected mock_inject_limit_exceeded, got %v", ferr)
		}
		if ferr.Status != http.StatusConflict {
			t.Fatalf("status = %d, want 409", ferr.Status)
		}
		if pending := store.Pending(); len(pending) != 0 {
			t.Fatalf("rejected push must not queue anything: %#v", pending)
		}
		if ferr := store.Push("inj", []*InjectedResponse{{Bytes: 1}, {Bytes: 1}}); ferr != nil {
			t.Fatalf("push at the limit: %v", ferr)
		}
		if ferr := store.Push("inj", []*InjectedResponse{{Bytes: 1}}); ferr == nil {
			t.Fatal("push beyond the limit must be rejected")
		}
	})
	t.Run("max_queues", func(t *testing.T) {
		store := NewInjectStore(1, 4, 1024)
		if ferr := store.Push("a", []*InjectedResponse{{Bytes: 1}}); ferr != nil {
			t.Fatalf("push a: %v", ferr)
		}
		if ferr := store.Push("b", []*InjectedResponse{{Bytes: 1}}); ferr == nil {
			t.Fatal("second queue must be rejected when max_queues is 1")
		}
		// 已有队列继续 push 不受 max_queues 影响。
		if ferr := store.Push("a", []*InjectedResponse{{Bytes: 1}}); ferr != nil {
			t.Fatalf("push to existing queue: %v", ferr)
		}
	})
	t.Run("max_response_bytes", func(t *testing.T) {
		store := NewInjectStore(4, 4, 8)
		if ferr := store.Push("inj", []*InjectedResponse{{Bytes: 9}}); ferr == nil {
			t.Fatal("oversized response must be rejected")
		}
		if ferr := store.Push("inj", []*InjectedResponse{{Bytes: 8}}); ferr != nil {
			t.Fatalf("push at max_response_bytes: %v", ferr)
		}
	})
}

// TestInjectStoreClearAndReset：DELETE 与 runtime/reset 的清理口径。
func TestInjectStoreClearAndReset(t *testing.T) {
	store := NewInjectStore(4, 4, 1024)
	for _, script := range []string{"a", "b"} {
		if ferr := store.Push(script, []*InjectedResponse{{Bytes: 1}, {Bytes: 1}}); ferr != nil {
			t.Fatalf("push %s: %v", script, ferr)
		}
	}
	if cleared := store.Clear("a"); cleared != 2 {
		t.Fatalf("clear a = %d, want 2", cleared)
	}
	scripts, responses := store.Reset()
	if scripts != 1 || responses != 2 {
		t.Fatalf("reset = %d scripts %d responses, want 1/2", scripts, responses)
	}
	if pending := store.Pending(); len(pending) != 0 {
		t.Fatalf("pending after reset = %#v", pending)
	}
}

// TestCompileInjectedResponseRejectsInvalid 锁定「编译失败当场拒绝」：
// 形状必须与剧本 output 相同，且过同一套 steps / 值 / 静态字节校验。
func TestCompileInjectedResponseRejectsInvalid(t *testing.T) {
	executor, admin := newInjectExecutor(t, "")
	tests := []struct {
		name    string
		raw     string
		wantMsg string
	}{
		{"unknown field", `{"content":"x","nope":1}`, "nope"},
		{"when not allowed", `{"when":[{"key":"request.count","op":"eq","expected":1}],"content":"x"}`, "when is not allowed"},
		{"explicit null", `{"content":null}`, "must not be null"},
		{"steps not terminated", `{"content":"x","steps":[{"op":"send"}]}`, "steps must end with end"},
		{"dangling variable", `{"content":"x","tool_calls":[{"name":"t","arguments":{"a":{"var":"ghost"}}}]}`, `references capture variable "ghost"`},
		{"not an object", `"just-a-string"`, "must be an object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ferr := CompileInjectedResponse(executor.Loaded, "inj", 0, []byte(tt.raw))
			if ferr == nil {
				t.Fatalf("expected rejection for %s", tt.raw)
			}
			if ferr.Code != model.CodeInjectInvalid {
				t.Fatalf("code = %s, want %s", ferr.Code, model.CodeInjectInvalid)
			}
			if ferr.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", ferr.Status)
			}
			if !strings.Contains(ferr.Message, tt.wantMsg) {
				t.Fatalf("message %q does not contain %q", ferr.Message, tt.wantMsg)
			}
		})
	}
	t.Run("unknown script", func(t *testing.T) {
		_, ferr := CompileInjectedResponse(executor.Loaded, "ghost", 0, []byte(`{"content":"x"}`))
		if ferr == nil || ferr.Code != model.CodeInjectInvalid {
			t.Fatalf("expected mock_inject_invalid, got %v", ferr)
		}
	})
	t.Run("admin push rejects bad script", func(t *testing.T) {
		if _, ferr := admin.InjectPush("ghost", []json.RawMessage{json.RawMessage(`{"content":"x"}`)}); ferr == nil {
			t.Fatal("unknown script_id must be rejected")
		}
		if _, ferr := admin.InjectPush("inj", nil); ferr == nil {
			t.Fatal("empty responses must be rejected")
		}
	})
}

// TestInjectHitTakesPriorityOverRounds 锁定主路径：命中注入 → 不再走 round 定位与 capture，
// 队列空 → 原样回落剧本。
func TestInjectHitTakesPriorityOverRounds(t *testing.T) {
	executor, admin := newInjectExecutor(t, "")
	responses := []json.RawMessage{
		json.RawMessage(`{"content":"injected-one"}`),
		json.RawMessage(`{"content":"injected-two"}`),
	}
	result, ferr := admin.InjectPush("inj", responses)
	if ferr != nil {
		t.Fatalf("push: %v", ferr)
	}
	if result["pending"] != 2 || result["script_id"] != "inj" {
		t.Fatalf("push result = %#v", result)
	}

	body, err := runOpenAI(t, executor, "inj", captureBody("hi"))
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	if !strings.Contains(body, "injected-one") {
		t.Fatalf("first response = %s, want injected-one", body)
	}
	records := executor.Capture.List()
	last := records[len(records)-1]
	if last.Injected == nil || last.Injected.ScriptID != "inj" || last.Injected.Index != 0 {
		t.Fatalf("injected record = %#v", last.Injected)
	}
	if last.MatchedBy != string(MatchByInject) {
		t.Fatalf("matched_by = %q, want %q", last.MatchedBy, MatchByInject)
	}
	if last.OutputIndex == nil || *last.OutputIndex != 0 {
		t.Fatalf("output_index = %v, want 0 (the injected ordinal)", last.OutputIndex)
	}

	body, err = runOpenAI(t, executor, "inj", captureBody("hi"))
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	if !strings.Contains(body, "injected-two") {
		t.Fatalf("second response = %s, want injected-two", body)
	}

	// 队列已被消费空：第三次请求回到剧本的 round。
	body, err = runOpenAI(t, executor, "inj", captureBody("hi"))
	if err != nil {
		t.Fatalf("third request: %v", err)
	}
	if !strings.Contains(body, "from-round") {
		t.Fatalf("third response = %s, want from-round", body)
	}
	records = executor.Capture.List()
	last = records[len(records)-1]
	if last.Injected != nil {
		t.Fatalf("fallback request must not be marked injected: %#v", last.Injected)
	}
	if queued := admin.InjectQueues(); len(queued["queues"].(map[string]any)) != 0 {
		t.Fatalf("queues after drain = %#v", queued)
	}
}

// TestInjectAdminClearAndRuntimeReset 锁定 DELETE 与 runtime/reset 两条清理路径。
func TestInjectAdminClearAndRuntimeReset(t *testing.T) {
	executor, admin := newInjectExecutor(t, "")
	if _, ferr := admin.InjectPush("inj", []json.RawMessage{json.RawMessage(`{"content":"one"}`)}); ferr != nil {
		t.Fatalf("push: %v", ferr)
	}
	cleared, ferr := admin.InjectClear("inj")
	if ferr != nil || cleared["cleared"] != 1 || cleared["pending"] != 0 {
		t.Fatalf("clear = %#v (ferr=%v)", cleared, ferr)
	}
	if _, ferr := admin.InjectClear(""); ferr == nil {
		t.Fatal("DELETE without script_id must be rejected")
	}
	// 清掉后请求回落剧本。
	body, err := runOpenAI(t, executor, "inj", captureBody("hi"))
	if err != nil {
		t.Fatalf("request after clear: %v", err)
	}
	if !strings.Contains(body, "from-round") {
		t.Fatalf("response after clear = %s", body)
	}

	// runtime/reset 同时清注入与信号。
	if _, ferr := admin.InjectPush("inj", []json.RawMessage{json.RawMessage(`{"content":"one"}`)}); ferr != nil {
		t.Fatalf("re-push: %v", ferr)
	}
	if _, ferr := admin.RaiseSignal("gate", utils.Number("1")); ferr != nil {
		t.Fatalf("raise: %v", ferr)
	}
	reset := admin.RuntimeReset()
	clearedCounts, ok := reset["cleared"].(map[string]any)
	if !ok {
		t.Fatalf("reset = %#v", reset)
	}
	if clearedCounts["inject_queues"] != 1 || clearedCounts["inject_responses"] != 1 ||
		clearedCounts["signal_names"] != 1 || clearedCounts["pending_signals"] != 1 {
		t.Fatalf("reset counts = %#v", clearedCounts)
	}
}

package service

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alexazhou/llm_mock_server/internal/constants"
	"github.com/alexazhou/llm_mock_server/internal/model"
)

func newExecutor(t *testing.T, serverYAML string, scripts map[string]string) *Executor {
	t.Helper()
	configPath := writeFixture(t, serverYAML, scripts)
	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	return NewExecutor(loaded)
}

func execute(executor *Executor, scriptID, protocol, body string) (int, *model.FrameworkError) {
	rec := httptest.NewRecorder()
	path := "/mock/" + scriptID + "/v1/" + map[string]string{
		"openai": "chat/completions", "anthropic": "messages", "responses": "responses",
	}[protocol]
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	execution, ferr := executor.Execute(rec, request, scriptID, protocol)
	if ferr != nil {
		return ferr.Status, ferr
	}
	// 错误路径由 Execute 内部释放租约；成功路径必须由调用方在响应写完后释放。
	execution.Release()
	return http.StatusOK, nil
}

func TestNoOutputMatchedDiagnostics(t *testing.T) {
	script := `version: 1
id: never
rounds:
  - outputs:
      - when:
          - name: only_third
            key: request.count
            op: eq
            expected: 3
        content: third
`
	executor := newExecutor(t, "", map[string]string{"never.yaml": script})
	status, ferr := execute(executor, "never", "openai", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusInternalServerError || ferr.Code != model.CodeOutputNotFound {
		t.Fatalf("expected 500 mock_output_not_found, got %d %v", status, ferr)
	}
	for _, key := range []string{"request_count", "output_count", "round_index", "candidates"} {
		if _, ok := ferr.Details[key]; !ok {
			t.Fatalf("details must contain %q: %#v", key, ferr.Details)
		}
	}
	candidates, ok := ferr.Details["candidates"].([]any)
	if !ok || len(candidates) != 1 {
		t.Fatalf("expected one candidate result, got %#v", ferr.Details["candidates"])
	}
	candidate := candidates[0].(map[string]any)
	if candidate["matched"] != false || candidate["index"] != 0 {
		t.Fatalf("unexpected candidate: %#v", candidate)
	}
	conditions := candidate["conditions"].([]any)
	condition := conditions[0].(map[string]any)
	if condition["key"] != "request.count" || condition["matched"] != false {
		t.Fatalf("unexpected condition: %#v", condition)
	}
}

func TestConditionEvaluatorError(t *testing.T) {
	script := `version: 1
id: cond
rounds:
  - outputs:
      - when:
          - key: request.header
            field: X-Multi
            op: eq
            expected: a
        content: matched
      - content: fallback
`
	executor := newExecutor(t, "", map[string]string{"cond.yaml": script})
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mock/cond/v1/chat/completions",
		bytes.NewBufferString(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Add("X-Multi", "a")
	request.Header.Add("X-Multi", "b")
	_, ferr := executor.Execute(rec, request, "cond", "openai")
	if ferr == nil || ferr.Code != model.CodeOutputConditionError {
		t.Fatalf("expected mock_output_condition_error, got %v", ferr)
	}
	if ferr.Status != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", ferr.Status)
	}
}

// TestAssertionDetailsSplitsKeyArguments 锁定 envelope 口径：key 只放系统 key 名，
// field / path 各自独立成字段，default_applied 恒出现（false 也给 false）。
func TestAssertionDetailsSplitsKeyArguments(t *testing.T) {
	headerScript := `version: 1
id: header-shape
assert:
  - name: tenant
    key: request.header
    field: X-Absent
    op: exists
rounds:
  - output:
      content: hi
`
	pathScript := `version: 1
id: path-shape
assert:
  - name: role_is_assistant
    key: request.round_input
    path: $[0].role
    op: eq
    expected: assistant
rounds:
  - output:
      content: hi
`
	defaultScript := `version: 1
id: default-shape
assert:
  - name: flag_defaulted
    key: request.header
    field: X-Flag
    op: eq
    expected: d
    default: d
  - name: always_fails
    key: request.model
    op: eq
    expected: other
rounds:
  - output:
      content: hi
`
	executor := newExecutor(t, "", map[string]string{
		"header.yaml": headerScript, "path.yaml": pathScript, "default.yaml": defaultScript,
	})
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	// header：key 不带 (field)，field 独立，无 path 字段。
	status, ferr := execute(executor, "header-shape", "openai", body)
	if status != 422 || ferr.Code != model.CodeAssertionFailed {
		t.Fatalf("expected 422 assertion failed, got %d %v", status, ferr)
	}
	assertion, ok := ferr.Details["assertion"].(map[string]any)
	if !ok {
		t.Fatalf("details.assertion missing: %#v", ferr.Details)
	}
	if assertion["key"] != "request.header" {
		t.Fatalf("key must be the bare system key name, got %#v", assertion["key"])
	}
	if assertion["field"] != "X-Absent" {
		t.Fatalf("field must be an independent field, got %#v", assertion["field"])
	}
	if _, has := assertion["path"]; has {
		t.Fatalf("path must be absent when the key has no path argument: %#v", assertion)
	}
	if applied, has := assertion["default_applied"]; !has || applied != false {
		t.Fatalf("default_applied must always be present (false here): %#v", assertion)
	}

	// path：key 不带 ($[0].role)，path 独立，无 field 字段。
	status, ferr = execute(executor, "path-shape", "openai", body)
	if status != 422 || ferr.Code != model.CodeAssertionFailed {
		t.Fatalf("expected 422 assertion failed, got %d %v", status, ferr)
	}
	assertion, ok = ferr.Details["assertion"].(map[string]any)
	if !ok {
		t.Fatalf("details.assertion missing: %#v", ferr.Details)
	}
	if assertion["key"] != "request.round_input" {
		t.Fatalf("key must be the bare system key name, got %#v", assertion["key"])
	}
	if assertion["path"] != "$[0].role" {
		t.Fatalf("path must be an independent field, got %#v", assertion["path"])
	}
	if _, has := assertion["field"]; has {
		t.Fatalf("field must be absent when the key has no field argument: %#v", assertion)
	}

	// default：命中 default 的那条在 details.assertions 里带 default_applied=true。
	status, ferr = execute(executor, "default-shape", "openai", body)
	if status != 422 || ferr.Code != model.CodeAssertionFailed {
		t.Fatalf("expected 422 assertion failed, got %d %v", status, ferr)
	}
	all, ok := ferr.Details["assertions"].([]any)
	if !ok || len(all) != 2 {
		t.Fatalf("details.assertions missing: %#v", ferr.Details)
	}
	first, ok := all[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected assertions[0]: %#v", all[0])
	}
	if first["default_applied"] != true || first["actual"] != "d" {
		t.Fatalf("default applied must be observable: %#v", first)
	}
}

func TestCountConsumptionRules(t *testing.T) {
	script := `version: 1
id: counted
rounds:
  - outputs:
      - when:
          - key: request.count
            op: eq
            expected: 1
        content: first
      - content: rest
`
	executor := newExecutor(t, "", map[string]string{"counted.yaml": script})
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	// 断言/解析/round 失败不计数：先制造一次 round 越界，再正常请求应拿到 count=1。
	multiRound := `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"x"}]}`
	if status, ferr := execute(executor, "counted", "openai", multiRound); status != 422 || ferr.Code != model.CodeRoundNotFound {
		t.Fatalf("expected round not found, got %d %v", status, ferr)
	}
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mock/counted/v1/chat/completions", bytes.NewBufferString(body))
	result, ferr := executor.Execute(rec, request, "counted", "openai")
	if ferr != nil {
		t.Fatalf("unexpected error: %v", ferr)
	}
	defer result.Release()
	if result.RequestCount != 1 || result.OutputIndex != 0 {
		t.Fatalf("round-not-found must not consume count: count=%d output=%d", result.RequestCount, result.OutputIndex)
	}
}

func TestCapacityRejectedBeforeBodyRead(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"hello.yaml": "version: 1\nid: hello\nrounds:\n  - output:\n      content: hi\n"})
	// 占满唯一容量，模拟并发中的活动请求。
	executor.Capacity = NewCapacity(1)
	if !executor.Capacity.TryAcquire() {
		t.Fatal("first acquire must succeed")
	}
	defer executor.Capacity.Release()

	status, ferr := execute(executor, "hello", "openai", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusServiceUnavailable || ferr.Code != model.CodeCapacityExceeded {
		t.Fatalf("expected 503 mock_capacity_exceeded, got %d %v", status, ferr)
	}
	if _, hasCount := ferr.Details["request_count"]; hasCount {
		t.Fatalf("capacity rejection must not allocate request_count: %#v", ferr.Details)
	}
}

func TestConcurrentRequestsShareRoundAndGetUniqueCounts(t *testing.T) {
	script := `version: 1
id: hello
rounds:
  - output:
      content: hi
`
	executor := newExecutor(t, "version: 1\nruntime:\n  max_active_requests: 64\n", map[string]string{"hello.yaml": script})
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	const workers = 20
	var wg sync.WaitGroup
	counts := make(chan uint64, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/mock/hello/v1/chat/completions", bytes.NewBufferString(body))
			result, ferr := executor.Execute(rec, request, "hello", "openai")
			if ferr != nil {
				t.Errorf("unexpected error: %v", ferr)
				return
			}
			defer result.Release()
			if result.RoundIndex != 1 {
				t.Errorf("concurrent same request must stay on round 1, got %d", result.RoundIndex)
			}
			counts <- result.RequestCount
		}()
	}
	wg.Wait()
	close(counts)
	seen := make(map[uint64]bool, workers)
	for count := range counts {
		if seen[count] {
			t.Fatalf("duplicate request.count %d", count)
		}
		seen[count] = true
	}
	if len(seen) != workers {
		t.Fatalf("expected %d unique counts, got %d", workers, len(seen))
	}
}

func TestCountersResetRequiresNoActiveRequests(t *testing.T) {
	counters := NewScriptCounters()
	counters.Next("openai")
	if !counters.Reset() {
		t.Fatal("reset with no active requests must succeed")
	}
	if counts := counters.Counts(); counts["openai"] != 0 {
		t.Fatalf("reset must zero counts, got %#v", counts)
	}
	counters.Acquire()
	if counters.Reset() {
		t.Fatal("reset must fail while a request is active")
	}
	counters.Release()
}

// ---- /mock/auto：按请求体 model 路由剧本（need_improve_2 §一） ----

const autoLeaseAliceScript = `version: 1
id: alice
rounds:
  - outputs:
      - when:
          - name: first_call
            key: request.count
            op: eq
            expected: 1
        content: alice-1
      - content: alice-later
`

const autoLeaseBobScript = `version: 1
id: bob
rounds:
  - output:
      content: bob reply
`

// TestAutoRouteResolvesScriptFromModel 锁定 service 层 auto 流水线：目标剧本由
// request.model 解析，执行结果与计数都归属到解析出的具体剧本；未命中的 model
// 返回 404 mock_script_not_found（details.script_id = model 名）且释放容量租约。
func TestAutoRouteResolvesScriptFromModel(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{
		"alice.yaml": autoLeaseAliceScript,
		"bob.yaml":   autoLeaseBobScript,
	})

	req := httptest.NewRequest(http.MethodPost, "/mock/auto/v1/chat/completions",
		bytes.NewBufferString(`{"model":"alice","messages":[{"role":"user","content":"hi"}]}`))
	execution, ferr := executor.Execute(httptest.NewRecorder(), req, constants.AutoScriptID, "openai")
	if ferr != nil {
		t.Fatalf("auto request with model=alice must succeed: %v", ferr)
	}
	if execution.ScriptID != "alice" || execution.RequestCount != 1 || execution.OutputIndex != 0 {
		t.Fatalf("unexpected auto execution result: %+v", *execution.ExecutionResult)
	}
	// 命中目标剧本后必须在响应写完前一直持有它的 active_requests 租约。
	if active := executor.Counters.For("alice").Active(); active != 1 {
		t.Fatalf("auto request must hold the resolved script's active_requests lease: active=%d", active)
	}
	if executor.Counters.For(constants.AutoScriptID) != nil {
		t.Fatalf("the virtual auto id must not own counters: %#v", executor.Counters.For(constants.AutoScriptID))
	}
	execution.Release()
	if active := executor.Counters.For("alice").Active(); active != 0 {
		t.Fatalf("alice active_requests after release = %d, want 0", active)
	}

	if _, ferr := executeAuto(executor, `{"model":"bob","messages":[{"role":"user","content":"hi"}]}`); ferr != nil {
		t.Fatalf("auto request with model=bob must succeed: %v", ferr)
	}
	if counts := executor.Counters.For("bob").Counts(); counts["openai"] != 1 {
		t.Fatalf("bob counts = %#v, want openai=1", counts)
	}
	if counts := executor.Counters.For("alice").Counts(); counts["openai"] != 1 {
		t.Fatalf("alice counts must stay 1 after a bob request: %#v", counts)
	}

	_, ferr = executeAuto(executor, `{"model":"ghost","messages":[{"role":"user","content":"hi"}]}`)
	if ferr == nil || ferr.Code != model.CodeScriptNotFound || ferr.Status != http.StatusNotFound {
		t.Fatalf("unknown model must return 404 mock_script_not_found, got %v", ferr)
	}
	if ferr.Message != "script ghost is not registered" {
		t.Fatalf("message = %q, want %q", ferr.Message, "script ghost is not registered")
	}
	if ferr.Details["script_id"] != "ghost" {
		t.Fatalf("details.script_id = %v, want the requested model name", ferr.Details["script_id"])
	}
	if active := executor.Capacity.Active(); active != 0 {
		t.Fatalf("global capacity must be released after the 404: active=%d", active)
	}
}

// executeAuto 直接驱动 Executor 的 auto 路由（不经过 HTTP 路由表）。
func executeAuto(executor *Executor, body string) (*ExecutionResult, *model.FrameworkError) {
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mock/auto/v1/chat/completions", bytes.NewBufferString(body))
	execution, ferr := executor.Execute(rec, request, constants.AutoScriptID, "openai")
	if ferr != nil {
		return nil, ferr
	}
	result := execution.ExecutionResult
	execution.Release()
	return result, nil
}

// blockingBody 是可控阻塞的请求体：首次 Read 时关闭 started，直到 release 才返回数据。
type blockingBody struct {
	data    []byte
	started chan struct{}
	release chan struct{}
	once    sync.Once
	offset  int
}

func newBlockingBody(t *testing.T, data string) *blockingBody {
	t.Helper()
	return &blockingBody{data: []byte(data), started: make(chan struct{}), release: make(chan struct{})}
}

func (b *blockingBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	if b.offset >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.offset:])
	b.offset += n
	return n, nil
}

func (b *blockingBody) Close() error { return nil }

// TestActiveRequestsLeaseTimingForExplicitAndAutoRoutes 锁定两条租约时机：
// 显式路由 /mock/<id>/v1/... 仍在读完 body 之前就占用该剧本的 active_requests
// （既有判据不变）；auto 路由在解析出 request.model 之前还不知道目标剧本，故读
// body 期间不占用，命中目标剧本后才占用。
func TestActiveRequestsLeaseTimingForExplicitAndAutoRoutes(t *testing.T) {
	executor := newExecutor(t, "version: 1\nruntime:\n  max_active_requests: 8\n", map[string]string{
		"alice.yaml": autoLeaseAliceScript,
		"bob.yaml":   autoLeaseBobScript,
	})
	body := `{"model":"alice","messages":[{"role":"user","content":"hi"}]}`

	run := func(scriptID, path string) (*blockingBody, chan *ExecutionResult, chan *model.FrameworkError) {
		blocking := newBlockingBody(t, body)
		request := httptest.NewRequest(http.MethodPost, path, blocking)
		results := make(chan *ExecutionResult, 1)
		errs := make(chan *model.FrameworkError, 1)
		go func() {
			execution, ferr := executor.Execute(httptest.NewRecorder(), request, scriptID, "openai")
			if ferr != nil {
				errs <- ferr
				return
			}
			result := execution.ExecutionResult
			execution.Release()
			results <- result
		}()
		<-blocking.started
		return blocking, results, errs
	}

	// ① 显式路由：body 还没读完，alice 的 active_requests 已 +1。
	blocking, results, errs := run("alice", "/mock/alice/v1/chat/completions")
	if active := executor.Counters.For("alice").Active(); active != 1 {
		t.Fatalf("explicit route must hold active_requests before the body is read: active=%d", active)
	}
	close(blocking.release)
	select {
	case ferr := <-errs:
		t.Fatalf("explicit request failed: %v", ferr)
	case result := <-results:
		if result.ScriptID != "alice" || result.RequestCount != 1 {
			t.Fatalf("unexpected explicit result: %+v", result)
		}
	}
	if active := executor.Counters.For("alice").Active(); active != 0 {
		t.Fatalf("alice active_requests after release = %d, want 0", active)
	}

	// ② auto 路由：读 body 期间还没解析出 model ⇒ 不占用任何剧本的 active_requests；
	//    解析命中 alice 后才占用，并在释放后归零。
	blocking, results, errs = run(constants.AutoScriptID, "/mock/auto/v1/chat/completions")
	if active := executor.Counters.For("alice").Active(); active != 0 {
		t.Fatalf("auto route must not hold script active_requests before request.model is parsed: active=%d", active)
	}
	if active := executor.Capacity.Active(); active != 1 {
		t.Fatalf("auto route must hold global capacity while reading the body: active=%d", active)
	}
	close(blocking.release)
	select {
	case ferr := <-errs:
		t.Fatalf("auto request failed: %v", ferr)
	case result := <-results:
		if result.ScriptID != "alice" || result.RequestCount != 2 {
			t.Fatalf("unexpected auto result: %+v", result)
		}
	}
	if active := executor.Counters.For("alice").Active(); active != 0 {
		t.Fatalf("alice active_requests after auto release = %d, want 0", active)
	}
}

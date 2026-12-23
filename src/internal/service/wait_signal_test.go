package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件是 wait.signal 的 HTTP 级验证：payload 变量如何进响应、三种 on_timeout、
// 挂起期间仍占 active_requests、客户端断开立即退出，以及并发等待的放行口径。

// signalGatewayScript 的前导 signal 等待决定了 arguments 里的 job_id。
const signalGatewayScript = `version: 1
id: sig
rounds:
  - output:
      content: ok
      tool_calls:
        - name: wait
          arguments:
            job_id: {var: gate, path: $.job_id}
      steps:
        - op: wait
          signal: gate_alice
          payload: gate
          timeout: 5s
        - op: send
        - op: end
`

// signalTimeoutScript 按 on_timeout 生成一个「只等不退」的剧本：
// 超时后分别 continue（继续）、abort（断连）、error（协议错误）。
func signalTimeoutScript(id, onTimeout string) string {
	return `version: 1
id: ` + id + `
rounds:
  - output:
      content: ok
      steps:
        - op: wait
          signal: never_raised
          timeout: 150ms
          on_timeout: ` + onTimeout + `
        - op: send
        - op: end
`
}

// signalNullPayloadScript 的 payload 变量带 path 引用：payload 为 null 时必须报错。
const signalNullPayloadScript = `version: 1
id: sig-null
rounds:
  - output:
      content: ok
      tool_calls:
        - name: wait
          arguments:
            job_id: {var: gate, path: $.job_id}
      steps:
        - op: wait
          signal: gate_alice
          payload: gate
          timeout: 150ms
        - op: send
        - op: end
`

// startSignalServer 用与 router 相同的租约边界启动一个真实 HTTP 服务：
// Execute → WriteOutput → Finish → Release。
func startSignalServer(t *testing.T, executor *Executor, scriptID string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/mock/"+scriptID+"/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		execution, ferr := executor.Execute(w, r, scriptID, "openai")
		if ferr != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(ferr.Status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code": ferr.Code, "message": ferr.Message,
			}})
			return
		}
		defer execution.Release()
		outcome := WriteOutput(w, r, execution.Prepared)
		execution.Finish(outcome)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

// httpResult 是一次异步请求的结果。
type httpResult struct {
	status int
	body   string
	err    error
}

// postAsync 在后台发起请求，结果通过 channel 返回。
func postAsync(url, body string) <-chan httpResult {
	out := make(chan httpResult, 1)
	go func() {
		resp, err := http.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			out <- httpResult{err: err}
			return
		}
		defer resp.Body.Close()
		raw, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			out <- httpResult{err: readErr}
			return
		}
		out <- httpResult{status: resp.StatusCode, body: string(raw)}
	}()
	return out
}

// waitingOn 判断是否已有请求在该信号名上挂起等待（pending 0 的名字只在有等待者时出现）。
func waitingOn(executor *Executor, name string) bool {
	_, exists := executor.Signals.PendingSignals()[name]
	return exists
}

// waitForRecord 等最新一条 capture 记录满足条件（响应体可能先到客户端，
// capture 的收尾随后才完成，因此记录面断言都要轮询）。
func waitForRecord(t *testing.T, executor *Executor, condition func(CaptureRecord) bool) CaptureRecord {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		records := executor.Capture.List()
		if len(records) > 0 && condition(records[len(records)-1]) {
			return records[len(records)-1]
		}
		time.Sleep(2 * time.Millisecond)
	}
	records := executor.Capture.List()
	t.Fatalf("capture record did not match in time; last = %#v", records[len(records)-1])
	return CaptureRecord{}
}

// awaitRequest 等后台请求返回结果（超时即失败）。
func awaitRequest(t *testing.T, results <-chan httpResult, what string) httpResult {
	t.Helper()
	select {
	case got := <-results:
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not finish in time", what)
		return httpResult{}
	}
}

// TestWaitSignalPayloadFeedsResponse 锁定主路径：前导 wait.signal 的 payload 变量
// 进入 arguments 并保留 JSON 数字原文，capture 记录 waited_signal。
func TestWaitSignalPayloadFeedsResponse(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"sig.yaml": signalGatewayScript})
	base := startSignalServer(t, executor, "sig")

	results := postAsync(base+"/mock/sig/v1/chat/completions", captureBody("hi"))
	waitFor(t, func() bool { return waitingOn(executor, "gate_alice") })

	if _, ferr := executor.Signals.Raise("gate_alice", map[string]any{"job_id": utils.Number("7")}); ferr != nil {
		t.Fatalf("raise: %v", ferr)
	}
	got := awaitRequest(t, results, "gateway request")
	if got.err != nil {
		t.Fatalf("request failed: %v", got.err)
	}
	if got.status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", got.status, got.body)
	}
	if !strings.Contains(got.body, `\"job_id\":7`) && !strings.Contains(got.body, `"job_id":7`) {
		t.Fatalf("response must carry the JSON number from the payload: %s", got.body)
	}

	last := waitForRecord(t, executor, func(record CaptureRecord) bool {
		return record.Result == "output" && len(record.WaitedSignal) == 1 && len(record.Steps) == 3
	})
	if len(last.WaitedSignal) != 1 {
		t.Fatalf("waited_signal = %#v, want exactly one entry", last.WaitedSignal)
	}
	waited := last.WaitedSignal[0]
	if waited.Name != "gate_alice" || waited.TimedOut {
		t.Fatalf("waited_signal entry = %#v", waited)
	}
	if len(last.Steps) != 3 {
		t.Fatalf("steps must keep all three diagnostics (wait/send/end): %#v", last.Steps)
	}
	firstStep, _ := last.Steps[0].(map[string]any)
	if firstStep["op"] != "wait" || firstStep["signal"] != "gate_alice" || firstStep["result"] != "ok" {
		t.Fatalf("first step diagnostic = %#v", firstStep)
	}
}

// TestWaitSignalTimeoutContinue：on_timeout 默认 continue，超时后继续发送。
func TestWaitSignalTimeoutContinue(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{
		"c.yaml": signalTimeoutScript("sig-continue", "continue"),
	})
	base := startSignalServer(t, executor, "sig-continue")

	got := awaitRequest(t, postAsync(base+"/mock/sig-continue/v1/chat/completions", captureBody("hi")), "continue request")
	if got.err != nil {
		t.Fatalf("request failed: %v", got.err)
	}
	if got.status != http.StatusOK || !strings.Contains(got.body, "ok") {
		t.Fatalf("status=%d body=%s", got.status, got.body)
	}
	last := waitForRecord(t, executor, func(record CaptureRecord) bool {
		return record.Result == "output" && len(record.WaitedSignal) == 1
	})
	if !last.WaitedSignal[0].TimedOut {
		t.Fatalf("waited_signal = %#v, want a timed-out entry", last.WaitedSignal)
	}
}

// TestWaitSignalTimeoutError：on_timeout: error 返回框架错误 mock_wait_timeout（504）。
func TestWaitSignalTimeoutError(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{
		"e.yaml": signalTimeoutScript("sig-error", "error"),
	})
	base := startSignalServer(t, executor, "sig-error")

	got := awaitRequest(t, postAsync(base+"/mock/sig-error/v1/chat/completions", captureBody("hi")), "error request")
	if got.err != nil {
		t.Fatalf("request failed: %v", got.err)
	}
	if got.status != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body=%s)", got.status, got.body)
	}
	if !strings.Contains(got.body, "mock_wait_timeout") {
		t.Fatalf("body = %s, want mock_wait_timeout", got.body)
	}
	last := waitForRecord(t, executor, func(record CaptureRecord) bool {
		return record.Result == "framework_error"
	})
	if last.FrameworkError == nil || last.FrameworkError.Code != "mock_wait_timeout" {
		t.Fatalf("framework_error = %#v", last.FrameworkError)
	}
}

// TestWaitSignalTimeoutAbort：on_timeout: abort 直接断连，不写任何字节。
func TestWaitSignalTimeoutAbort(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{
		"a.yaml": signalTimeoutScript("sig-abort", "abort"),
	})
	base := startSignalServer(t, executor, "sig-abort")

	got := awaitRequest(t, postAsync(base+"/mock/sig-abort/v1/chat/completions", captureBody("hi")), "abort request")
	if got.err == nil {
		t.Fatalf("expected the connection to be aborted, got status %d body %s", got.status, got.body)
	}
	last := waitForRecord(t, executor, func(record CaptureRecord) bool {
		return record.Result == "aborted" && record.EndReason == "abort"
	})
	if last.WrittenBytes != 0 {
		t.Fatalf("aborted response must not write any byte, wrote %d", last.WrittenBytes)
	}
	if len(last.WaitedSignal) != 1 || !last.WaitedSignal[0].TimedOut {
		t.Fatalf("waited_signal = %#v", last.WaitedSignal)
	}
}

// TestWaitSignalNullPayloadReportsVariablePath：payload 为 null 且引用带 path 时，
// prepare 必须报错并点名变量与路径（有 default 才用 default）。
func TestWaitSignalNullPayloadReportsVariablePath(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"n.yaml": signalNullPayloadScript})
	base := startSignalServer(t, executor, "sig-null")

	got := awaitRequest(t, postAsync(base+"/mock/sig-null/v1/chat/completions", captureBody("hi")), "null payload request")
	if got.err != nil {
		t.Fatalf("request failed: %v", got.err)
	}
	if got.status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", got.status, got.body)
	}
	if !strings.Contains(got.body, "mock_output_prepare_error") {
		t.Fatalf("body = %s, want mock_output_prepare_error", got.body)
	}
	if !strings.Contains(got.body, "gate") || !strings.Contains(got.body, "$.job_id") {
		t.Fatalf("error must name the variable and the path: %s", got.body)
	}
}

// TestWaitSignalHoldsActiveRequests：挂起期间仍占 active_requests，信号到达后释放。
func TestWaitSignalHoldsActiveRequests(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"sig.yaml": signalGatewayScript})
	base := startSignalServer(t, executor, "sig")
	counters := executor.Counters.For("sig")

	results := postAsync(base+"/mock/sig/v1/chat/completions", captureBody("hi"))
	waitFor(t, func() bool { return counters.Active() == 1 })
	if counters.Active() != 1 {
		t.Fatalf("active = %d, want 1 while waiting for the signal", counters.Active())
	}
	if _, ferr := executor.Signals.Raise("gate_alice", map[string]any{"job_id": utils.Number("1")}); ferr != nil {
		t.Fatalf("raise: %v", ferr)
	}
	got := awaitRequest(t, results, "waiting request")
	if got.err != nil || got.status != http.StatusOK {
		t.Fatalf("request failed: %#v", got)
	}
	waitFor(t, func() bool { return counters.Active() == 0 })
}

// TestWaitSignalClientDisconnect：客户端断开后等待立即退出并释放租约。
func TestWaitSignalClientDisconnect(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"sig.yaml": signalGatewayScript})
	base := startSignalServer(t, executor, "sig")
	counters := executor.Counters.For("sig")

	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/mock/sig/v1/chat/completions",
		strings.NewReader(captureBody("hi")))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	results := make(chan httpResult, 1)
	go func() {
		resp, err := http.DefaultClient.Do(request)
		if err != nil {
			results <- httpResult{err: err}
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		results <- httpResult{status: resp.StatusCode, body: string(raw)}
	}()

	waitFor(t, func() bool { return counters.Active() == 1 })
	waitFor(t, func() bool { return waitingOn(executor, "gate_alice") })
	cancel()
	awaitRequest(t, results, "cancelled request")
	waitFor(t, func() bool { return counters.Active() == 0 })
	waitForRecord(t, executor, func(record CaptureRecord) bool {
		return record.Result == "client_cancel"
	})
}

// TestWaitSignalConcurrentWaiters：N 个并发等待者共享一个信号名，
// 一次 raise 只放行一个，raise N 次后全部放行。
func TestWaitSignalConcurrentWaiters(t *testing.T) {
	const waiters = 4
	executor := newExecutor(t, "", map[string]string{"sig.yaml": signalGatewayScript})
	base := startSignalServer(t, executor, "sig")

	done := make(chan httpResult, waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			resp, err := http.Post(base+"/mock/sig/v1/chat/completions", "application/json",
				strings.NewReader(captureBody("hi")))
			if err != nil {
				done <- httpResult{err: err}
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			done <- httpResult{status: resp.StatusCode, body: string(raw)}
		}()
	}
	waitFor(t, func() bool { return executor.Counters.For("sig").Active() == waiters })

	if _, ferr := executor.Signals.Raise("gate_alice", map[string]any{"job_id": utils.Number("1")}); ferr != nil {
		t.Fatalf("raise: %v", ferr)
	}
	first := awaitRequest(t, done, "first released waiter")
	if first.err != nil || first.status != http.StatusOK {
		t.Fatalf("first released waiter = %#v", first)
	}
	// 一条信号只放行一个等待者：其余三个仍在挂起（队列里没有待消费 payload）。
	time.Sleep(100 * time.Millisecond)
	if active := executor.Counters.For("sig").Active(); active != waiters-1 {
		t.Fatalf("active = %d, want %d (one signal releases exactly one waiter)", active, waiters-1)
	}
	if pending := executor.Signals.PendingSignals()["gate_alice"]; pending != 0 {
		t.Fatalf("pending = %d, want 0 after the signal was consumed", pending)
	}
	for i := 1; i < waiters; i++ {
		if _, ferr := executor.Signals.Raise("gate_alice", map[string]any{"job_id": utils.Number("2")}); ferr != nil {
			t.Fatalf("raise %d: %v", i, ferr)
		}
	}
	for i := 1; i < waiters; i++ {
		got := awaitRequest(t, done, "remaining waiter")
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("remaining waiter %d = %#v", i, got)
		}
	}
	waitFor(t, func() bool { return executor.Counters.For("sig").Active() == 0 })
}

// signalTailScript 的 signal 等待发生在首个 send 之后（写入阶段）：
// 只能带 timeout（超时按 continue 继续），或作为末步无限等。
func signalTailScript(id, waitStep string) string {
	return `version: 1
id: ` + id + `
rounds:
  - output:
      content: ok
      steps:
        - op: send
` + waitStep + `        - op: end
`
}

// TestWaitSignalWritePhaseTimeout：写入阶段的 wait.signal 超时后继续，不阻塞响应结束。
func TestWaitSignalWritePhaseTimeout(t *testing.T) {
	script := signalTailScript("sig-tail", "        - op: wait\n          signal: tail_gate\n          timeout: 100ms\n")
	executor := newExecutor(t, "", map[string]string{"tail.yaml": script})
	base := startSignalServer(t, executor, "sig-tail")

	got := awaitRequest(t, postAsync(base+"/mock/sig-tail/v1/chat/completions", captureBody("hi")), "tail wait request")
	if got.err != nil {
		t.Fatalf("request failed: %v", got.err)
	}
	if got.status != http.StatusOK || !strings.Contains(got.body, "ok") {
		t.Fatalf("status=%d body=%s", got.status, got.body)
	}
	// 响应体可能先到客户端，capture 的收尾随后完成：等记录落定再断言。
	last := waitForRecord(t, executor, func(record CaptureRecord) bool {
		return record.Result == "output" && len(record.WaitedSignal) == 1
	})
	if last.WaitedSignal[0].Name != "tail_gate" || !last.WaitedSignal[0].TimedOut {
		t.Fatalf("waited_signal = %#v", last.WaitedSignal)
	}
}

// TestWaitSignalWritePhaseInfinite：末步无限等由信号放行，signal 到达后响应正常结束。
func TestWaitSignalWritePhaseInfinite(t *testing.T) {
	// 无限等必须是末步，所以这个剧本没有 end。
	script := `version: 1
id: sig-tail-inf
rounds:
  - output:
      content: ok
      steps:
        - op: send
        - op: wait
          signal: tail_gate
`
	executor := newExecutor(t, "", map[string]string{"tail-inf.yaml": script})
	base := startSignalServer(t, executor, "sig-tail-inf")

	results := postAsync(base+"/mock/sig-tail-inf/v1/chat/completions", captureBody("hi"))
	waitFor(t, func() bool { return waitingOn(executor, "tail_gate") })
	if active := executor.Counters.For("sig-tail-inf").Active(); active != 1 {
		t.Fatalf("active = %d, want 1 while the trailing wait hangs", active)
	}
	if _, ferr := executor.Signals.Raise("tail_gate", nil); ferr != nil {
		t.Fatalf("raise: %v", ferr)
	}
	got := awaitRequest(t, results, "infinite tail wait request")
	if got.err != nil || got.status != http.StatusOK {
		t.Fatalf("request failed: %#v", got)
	}
	waitFor(t, func() bool { return executor.Counters.For("sig-tail-inf").Active() == 0 })
}

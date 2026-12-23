package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// 本文件覆盖事件注入（inject）与测试信号（signal）的管理接口 HTTP 层：
// 路由、方法校验、请求体校验与响应体形状。

// doAdminRequest 发一个任意方法的请求，返回状态码与原始响应体。
func doAdminRequest(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, url, err)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp.StatusCode, string(raw)
}

// TestInjectEndpointLifecycle 覆盖 inject.json 的 POST / GET / DELETE 与命中效果。
func TestInjectEndpointLifecycle(t *testing.T) {
	base := adminServer(t, map[string]string{"hello.yaml": helloScript})

	var injected struct {
		ScriptID string `json:"script_id"`
		Pending  int    `json:"pending"`
	}
	status, raw := postJSON(t, base+"/_test/inject.json",
		`{"script_id":"hello","responses":[{"content":"injected-hello"}]}`, &injected)
	if status != http.StatusOK {
		t.Fatalf("POST inject = %d: %s", status, raw)
	}
	if injected.ScriptID != "hello" || injected.Pending != 1 {
		t.Fatalf("POST inject response = %+v", injected)
	}

	var queues struct {
		Queues map[string]struct {
			Pending int `json:"pending"`
		} `json:"queues"`
	}
	if status := getJSON(t, base+"/_test/inject.json", &queues); status != http.StatusOK {
		t.Fatalf("GET inject = %d", status)
	}
	if queues.Queues["hello"].Pending != 1 {
		t.Fatalf("queues = %+v", queues)
	}

	// 命中注入：响应来自注入队列，不再是剧本的 "Hi"。
	status, body := postJSON(t, base+"/mock/hello/v1/chat/completions", chatBody, nil)
	if status != http.StatusOK || !strings.Contains(body, "injected-hello") {
		t.Fatalf("injected response = %d %s", status, body)
	}
	// 队列已空：下一次请求回到剧本。
	status, body = postJSON(t, base+"/mock/hello/v1/chat/completions", chatBody, nil)
	if status != http.StatusOK || !strings.Contains(body, "Hi") {
		t.Fatalf("fallback response = %d %s", status, body)
	}

	if status, raw := postJSON(t, base+"/_test/inject.json",
		`{"script_id":"hello","responses":[{"content":"a"},{"content":"b"}]}`, nil); status != http.StatusOK {
		t.Fatalf("re-push = %d: %s", status, raw)
	}
	var cleared struct {
		ScriptID string `json:"script_id"`
		Cleared  int    `json:"cleared"`
		Pending  int    `json:"pending"`
	}
	status, raw = doAdminRequest(t, http.MethodDelete, base+"/_test/inject.json?script_id=hello", "")
	if status != http.StatusOK {
		t.Fatalf("DELETE inject = %d: %s", status, raw)
	}
	if err := json.Unmarshal([]byte(raw), &cleared); err != nil {
		t.Fatalf("decode delete: %v (%s)", err, raw)
	}
	if cleared.Cleared != 2 || cleared.Pending != 0 {
		t.Fatalf("delete response = %+v", cleared)
	}
}

// TestInjectEndpointRejectsBadInput 覆盖 400/405 与超限拒绝。
func TestInjectEndpointRejectsBadInput(t *testing.T) {
	base := adminServer(t, map[string]string{"hello.yaml": helloScript})

	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"unknown script", `{"script_id":"ghost","responses":[{"content":"x"}]}`, http.StatusBadRequest, "mock_inject_invalid"},
		{"missing script_id", `{"responses":[{"content":"x"}]}`, http.StatusBadRequest, "mock_inject_invalid"},
		{"empty responses", `{"script_id":"hello","responses":[]}`, http.StatusBadRequest, "mock_inject_invalid"},
		{"bad output shape", `{"script_id":"hello","responses":[{"content":"x","nope":1}]}`, http.StatusBadRequest, "mock_inject_invalid"},
		{"unknown body field", `{"script_id":"hello","responses":[{"content":"x"}],"extra":1}`, http.StatusBadRequest, "mock_invalid_json"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			status, raw := postJSON(t, base+"/_test/inject.json", tt.body, nil)
			if status != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", status, tt.wantStatus, raw)
			}
			if !strings.Contains(raw, tt.wantCode) {
				t.Fatalf("body %s does not contain %s", raw, tt.wantCode)
			}
		})
	}
	t.Run("DELETE without script_id", func(t *testing.T) {
		status, raw := doAdminRequest(t, http.MethodDelete, base+"/_test/inject.json", "")
		if status != http.StatusBadRequest || !strings.Contains(raw, "mock_inject_invalid") {
			t.Fatalf("status=%d body=%s", status, raw)
		}
	})
	t.Run("method not allowed", func(t *testing.T) {
		status, raw := doAdminRequest(t, http.MethodPut, base+"/_test/inject.json", "")
		if status != http.StatusMethodNotAllowed || !strings.Contains(raw, "mock_method_not_allowed") {
			t.Fatalf("status=%d body=%s", status, raw)
		}
	})
}

// TestSignalEndpoints 覆盖 signals.json 与 signals/{name}.json 的读写与清理。
func TestSignalEndpoints(t *testing.T) {
	base := adminServer(t, map[string]string{"hello.yaml": helloScript})

	var empty struct {
		Signals map[string]struct {
			Pending int `json:"pending"`
		} `json:"signals"`
	}
	if status := getJSON(t, base+"/_test/signals.json", &empty); status != http.StatusOK {
		t.Fatalf("GET signals = %d", status)
	}
	if len(empty.Signals) != 0 {
		t.Fatalf("signals must start empty: %+v", empty.Signals)
	}

	var raised struct {
		Name    string `json:"name"`
		Pending int    `json:"pending"`
	}
	status, raw := postJSON(t, base+"/_test/signals/gate_alice.json", `{"payload":{"job_id":7}}`, &raised)
	if status != http.StatusOK {
		t.Fatalf("POST signal = %d: %s", status, raw)
	}
	if raised.Name != "gate_alice" || raised.Pending != 1 {
		t.Fatalf("raise response = %+v", raised)
	}

	var listed struct {
		Signals map[string]struct {
			Pending int `json:"pending"`
		} `json:"signals"`
	}
	getJSON(t, base+"/_test/signals.json", &listed)
	if listed.Signals["gate_alice"].Pending != 1 {
		t.Fatalf("signals = %+v", listed.Signals)
	}

	// payload 省略等价于 null：pending 继续累加。
	if status, raw := postJSON(t, base+"/_test/signals/gate_alice.json", "", &raised); status != http.StatusOK {
		t.Fatalf("POST signal without payload = %d: %s", status, raw)
	}
	if raised.Pending != 2 {
		t.Fatalf("pending after null payload = %d, want 2", raised.Pending)
	}

	var cleared struct {
		Name    string `json:"name"`
		Cleared int    `json:"cleared"`
		Pending int    `json:"pending"`
	}
	status, raw = doAdminRequest(t, http.MethodDelete, base+"/_test/signals/gate_alice.json", "")
	if status != http.StatusOK {
		t.Fatalf("DELETE signal = %d: %s", status, raw)
	}
	_ = json.Unmarshal([]byte(raw), &cleared)
	if cleared.Cleared != 2 || cleared.Pending != 0 {
		t.Fatalf("delete response = %+v", cleared)
	}

	t.Run("invalid signal name", func(t *testing.T) {
		status, raw := postJSON(t, base+"/_test/signals/1bad.json", "", nil)
		if status != http.StatusBadRequest || !strings.Contains(raw, "mock_signal_invalid") {
			t.Fatalf("status=%d body=%s", status, raw)
		}
	})
	t.Run("unknown signal path", func(t *testing.T) {
		status, raw := postJSON(t, base+"/_test/signals/gate.txt", "", nil)
		if status != http.StatusNotFound {
			t.Fatalf("status=%d body=%s", status, raw)
		}
	})
	t.Run("method not allowed", func(t *testing.T) {
		status, raw := doAdminRequest(t, http.MethodGet, base+"/_test/signals/gate.json", "")
		if status != http.StatusMethodNotAllowed {
			t.Fatalf("status=%d body=%s", status, raw)
		}
	})
}

// TestRuntimeResetEndpoint 覆盖 runtime/reset.json 的清理计数。
func TestRuntimeResetEndpoint(t *testing.T) {
	base := adminServer(t, map[string]string{"hello.yaml": helloScript})
	postJSON(t, base+"/_test/inject.json", `{"script_id":"hello","responses":[{"content":"a"},{"content":"b"}]}`, nil)
	postJSON(t, base+"/_test/signals/gate.json", `{"payload":1}`, nil)

	var reset struct {
		Cleared struct {
			InjectQueues    int `json:"inject_queues"`
			InjectResponses int `json:"inject_responses"`
			SignalNames     int `json:"signal_names"`
			PendingSignals  int `json:"pending_signals"`
		} `json:"cleared"`
	}
	if status, raw := postJSON(t, base+"/_test/runtime/reset.json", "", &reset); status != http.StatusOK {
		t.Fatalf("POST runtime/reset = %d: %s", status, raw)
	}
	if reset.Cleared.InjectQueues != 1 || reset.Cleared.InjectResponses != 2 ||
		reset.Cleared.SignalNames != 1 || reset.Cleared.PendingSignals != 1 {
		t.Fatalf("cleared = %+v", reset.Cleared)
	}
	// 清理后注入队列与信号都为空。
	var queues struct {
		Queues map[string]any `json:"queues"`
	}
	getJSON(t, base+"/_test/inject.json", &queues)
	if len(queues.Queues) != 0 {
		t.Fatalf("queues after reset = %+v", queues.Queues)
	}
	var signals struct {
		Signals map[string]any `json:"signals"`
	}
	getJSON(t, base+"/_test/signals.json", &signals)
	if len(signals.Signals) != 0 {
		t.Fatalf("signals after reset = %+v", signals.Signals)
	}
	t.Run("method not allowed", func(t *testing.T) {
		status, _ := doAdminRequest(t, http.MethodGet, base+"/_test/runtime/reset.json", "")
		if status != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", status)
		}
	})
}

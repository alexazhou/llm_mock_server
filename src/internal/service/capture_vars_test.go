package service

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureBody 构造一个带房间名与 sessionId 的 openai 请求体。
func captureBody(userText string) string {
	return `{"model":"m","messages":[{"role":"user","content":"` + userText + `"}]}`
}

// runOpenAI 发一次 openai 请求，返回响应体与框架错误。
func runOpenAI(t *testing.T, executor *Executor, scriptID, body string) (string, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mock/"+scriptID+"/v1/chat/completions",
		bytes.NewBufferString(body))
	execution, ferr := executor.Execute(rec, request, scriptID, "openai")
	if ferr != nil {
		return "", ferr
	}
	outcome := WriteOutput(rec, request, execution.Prepared)
	execution.Finish(outcome)
	execution.Release()
	return rec.Body.String(), nil
}

// TestCaptureCompileErrors 覆盖加载期必须拒绝的 capture 写法。
func TestCaptureCompileErrors(t *testing.T) {
	tests := []struct {
		name    string
		capture string
		wantMsg string
	}{
		{
			name:    "no capture group",
			capture: "  - name: room\n    key: request.body\n    regex: 'roomName: \\S+'\n",
			wantMsg: "has no capture group",
		},
		{
			name:    "invalid regex",
			capture: "  - name: room\n    key: request.body\n    regex: 'roomName: (\\S+'\n",
			wantMsg: "invalid regex",
		},
		{
			name:    "group out of range",
			capture: "  - name: room\n    key: request.body\n    regex: '(a)(b)'\n    group: 3\n",
			wantMsg: "out of range",
		},
		{
			name:    "vars count mismatch",
			capture: "  - vars: [room]\n    key: request.body\n    regex: '(a)(b)'\n",
			wantMsg: "has 2 capture groups but vars lists 1 names",
		},
		{
			name:    "name and vars",
			capture: "  - name: room\n    vars: [a, b]\n    key: request.body\n    regex: '(a)(b)'\n",
			wantMsg: "mutually exclusive",
		},
		{
			name:    "neither name nor vars",
			capture: "  - key: request.body\n    regex: '(a)'\n",
			wantMsg: "declare the captured value with name (single) or vars (several)",
		},
		{
			name:    "vars without regex",
			capture: "  - vars: [a]\n    key: request.body\n",
			wantMsg: "vars requires regex",
		},
		{
			name:    "group without regex",
			capture: "  - name: a\n    group: 1\n    key: request.body\n",
			wantMsg: "group requires regex",
		},
		{
			name:    "vars and group",
			capture: "  - vars: [a, b]\n    group: 1\n    key: request.body\n    regex: '(a)(b)'\n",
			wantMsg: "vars and group are mutually exclusive",
		},
		{
			name:    "duplicate variable",
			capture: "  - name: room\n    key: request.body\n    regex: '(a)'\n  - name: room\n    key: request.body\n    regex: '(b)'\n",
			wantMsg: "duplicate capture variable",
		},
		{
			// 变量名不允许点号，系统 key 形态（request.*）因此不可能被用作变量名。
			name:    "system key shape as name",
			capture: "  - name: request.room\n    key: request.body\n    regex: '(a)'\n",
			wantMsg: "invalid variable name",
		},
		{
			name:    "invalid variable name",
			capture: "  - name: 1room\n    key: request.body\n    regex: '(a)'\n",
			wantMsg: "invalid variable name",
		},
		{
			name:    "missing key",
			capture: "  - name: room\n    regex: '(a)'\n",
			wantMsg: "key is required",
		},
		{
			name:    "unknown system key",
			capture: "  - name: room\n    key: request.nope\n    regex: '(a)'\n",
			wantMsg: "unknown system key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := "version: 1\nid: c\nrounds:\n  - input:\n      capture:\n" + indentYAML(tt.capture) +
				"    output: {content: ok}\n"
			_, err := Load(writeFixture(t, "", map[string]string{"c.yaml": script}))
			if err == nil {
				t.Fatalf("expected load error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantMsg)
			}
		})
	}
}

// TestCaptureDanglingReferenceRejected 确认 output 引用未声明变量会在加载期失败。
func TestCaptureDanglingReferenceRejected(t *testing.T) {
	script := `version: 1
id: d
rounds:
  - input:
      capture:
        - name: room
          key: request.body
          regex: '(room)'
    output:
      content: {var: session}
`
	_, err := Load(writeFixture(t, "", map[string]string{"d.yaml": script}))
	if err == nil {
		t.Fatal("expected dangling variable reference to be rejected")
	}
	if !strings.Contains(err.Error(), `references capture variable "session"`) {
		t.Fatalf("error %q does not point at the dangling variable", err.Error())
	}
}

// TestCaptureVarUsedInUsageRejected 确认 usage 里用捕获变量会加载期报错。
func TestCaptureVarUsedInUsageRejected(t *testing.T) {
	script := `version: 1
id: u
rounds:
  - input:
      capture:
        - name: n
          key: request.body
          regex: 'n=(\d+)'
    output:
      content: ok
      config:
        usage:
          output_tokens: {var: n}
`
	_, err := Load(writeFixture(t, "", map[string]string{"u.yaml": script}))
	if err == nil {
		t.Fatal("expected capture variable in usage to be rejected")
	}
	if !strings.Contains(err.Error(), "capture variables cannot be used in usage") {
		t.Fatalf("error %q does not explain the usage restriction", err.Error())
	}
}

// TestCaptureFillsToolArguments 验证正则捕获回填到 tool_calls.arguments。
func TestCaptureFillsToolArguments(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: room
          key: request.body
          regex: 'roomName: (\S+)'
        - key: request.body
          regex: 'roomName: (\S+)[\s\S]*?sessionId: (\S+)'
          vars: [room2, session]
    output:
      tool_calls:
        - name: send_chat_msg
          arguments:
            room_name: {var: room}
            session: {var: session}
            pair: {var: room2}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	// 结尾留一个空格：正则用 (\S+) 取值，避免把 JSON 的收尾引号吃进变量。
	body, err := runOpenAI(t, executor, "api", captureBody(`roomName: kitchen sessionId: s-42 `))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	for _, want := range []string{`\"room_name\":\"kitchen\"`, `\"session\":\"s-42\"`, `\"pair\":\"kitchen\"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body %q does not contain %q", body, want)
		}
	}
	// 诊断面：vars 原样记录。
	records := executor.Capture.List()
	last := records[len(records)-1]
	if last.Vars["room"] != "kitchen" || last.Vars["session"] != "s-42" {
		t.Fatalf("capture vars = %v, want room=kitchen session=s-42", last.Vars)
	}
}

// TestCaptureGroupSelectsSecondParen 验证单值形态的 group 指定。
func TestCaptureGroupSelectsSecondParen(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: second
          key: request.body
          regex: 'roomName: (\S+) sessionId: (\S+)'
          group: 2
    output:
      content: {var: second}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	body, err := runOpenAI(t, executor, "api", captureBody(`roomName: kitchen sessionId: s-42`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, "s-42") || strings.Contains(body, "kitchen") {
		t.Fatalf("group: 2 must capture the second paren, got %q", body)
	}
}

// TestCaptureMissingVariableAndDefault 验证缺失变量：有 default 用 default，没有则明确报错。
func TestCaptureMissingVariableAndDefault(t *testing.T) {
	withDefault := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: room
          key: request.body
          regex: 'roomName: (\S+)'
    output:
      tool_calls:
        - name: send_chat_msg
          arguments:
            room_name: {var: room, default: general}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": withDefault})
	body, err := runOpenAI(t, executor, "api", captureBody(`no room here`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, `\"room_name\":\"general\"`) {
		t.Fatalf("default must be used when the capture misses, got %q", body)
	}

	withoutDefault := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: room
          key: request.body
          regex: 'roomName: (\S+)'
    output:
      content: {var: room}
`
	executor = newExecutor(t, "", map[string]string{"api.yaml": withoutDefault})
	_, err = runOpenAI(t, executor, "api", captureBody(`no room here`))
	if err == nil {
		t.Fatal("expected an error when a captured variable is missing without default")
	}
	if !strings.Contains(err.Error(), `capture variable "room" is not present`) {
		t.Fatalf("error %q does not name the missing variable", err.Error())
	}
}

// TestCaptureOptionalGroupNotParticipating 验证可选组未参与匹配时按缺失处理，不写空串。
func TestCaptureOptionalGroupNotParticipating(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: room
          key: request.body
          regex: 'roomName: (\S+)( sessionId: (\S+))?'
          group: 3
    output:
      content: {var: room, default: absent}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	body, err := runOpenAI(t, executor, "api", captureBody(`roomName: kitchen`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, "absent") {
		t.Fatalf("non-participating optional group must be missing (default used), got %q", body)
	}
	records := executor.Capture.List()
	if _, ok := records[len(records)-1].Vars["room"]; ok {
		t.Fatalf("non-participating group must not be written as empty string, got %v", records[len(records)-1].Vars)
	}
}

// TestCaptureDirectValueKeepsType 验证省略 regex 的直取保留原始 JSON 类型。
func TestCaptureDirectValueKeepsType(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: num
          key: request.json_body
          path: $.n
        - name: flag
          key: request.json_body
          path: $.flag
    output:
      tool_calls:
        - name: echo
          arguments:
            n: {var: num}
            flag: {var: flag}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	body, err := runOpenAI(t, executor, "api", `{"model":"m","n":7,"flag":true,"messages":[{"role":"user","content":"x"}]}`)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, `\"n\":7`) || !strings.Contains(body, `\"flag\":true`) {
		t.Fatalf("direct capture must keep JSON types, got %q", body)
	}
}

// TestCaptureIntoTextFieldRequiresString 验证文本字段要求字符串，非字符串明确报错。
func TestCaptureIntoTextFieldRequiresString(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: num
          key: request.json_body
          path: $.n
    output:
      content: {var: num}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	_, err := runOpenAI(t, executor, "api", `{"model":"m","n":7,"messages":[{"role":"user","content":"x"}]}`)
	if err == nil {
		t.Fatal("expected content to reject a non-string capture value")
	}
	if !strings.Contains(err.Error(), "must resolve to a string") {
		t.Fatalf("error %q does not explain the string requirement", err.Error())
	}
}

// TestAssertScopeFirstAndEvery 验证 assert_scope 的执行时机，并确认 capture 不受它影响
// （剧本里同时声明 capture：断言被跳过的那一轮，变量仍然必须被抓到）。
func TestAssertScopeFirstAndEvery(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - range: 0-2
    input:
      assert:
        - key: request.body
          op: contains
          expected: 'guard'
      capture:
        - name: room
          key: request.body
          regex: 'roomName: (\S+)'
    output:
      content: {var: room, default: no-room}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	// 首项（output_count=0）带 guard 通过并捕获；后续轮次即使不带 guard 也不再校验。
	if _, err := runOpenAI(t, executor, "api", captureBody("guard roomName: kitchen ")); err != nil {
		t.Fatalf("first position must run the assertion: %v", err)
	}
	// output_count=1 走 first 跳过断言的分支：断言里的 guard 不在请求里也不该失败，
	// 同时 capture 必须照常执行（变量抓到 balcony，而不是落到 default）。
	// 注意请求里要带一条 assistant 历史，output_count 才是 1。
	body, err := runOpenAI(t, executor, "api",
		`{"model":"m","messages":[{"role":"user","content":"roomName: balcony "},{"role":"assistant","content":"a"}]}`)
	if err != nil {
		t.Fatalf("first scope must skip the assertion on later positions: %v", err)
	}
	if !strings.Contains(body, "balcony") {
		t.Fatalf("capture must still run when the assertion is skipped, body = %q", body)
	}

	everyScript := strings.Replace(script, "    input:", "    input:\n      assert_scope: every", 1)
	executor = newExecutor(t, "", map[string]string{"api.yaml": everyScript})
	if _, err := runOpenAI(t, executor, "api", openaiBody(1)); err == nil {
		t.Fatal("assert_scope: every must run the assertion on every match")
	}
}

// TestAssertScopeNeverRunWarning 验证「写了断言但永不执行」会给加载期告警。
func TestAssertScopeNeverRunWarning(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - range: 0
    output: {content: a}
  - default: true
    input:
      assert:
        - key: request.body
          op: contains
          expected: x
    output: {content: b}
`
	loaded, err := Load(writeFixture(t, "", map[string]string{"api.yaml": script}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	found := false
	for _, warning := range loaded.Warnings {
		if strings.Contains(warning, "input.assert only runs on the first position") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a never-run assertion warning, got %v", loaded.Warnings)
	}
}

// indentYAML 把一段 YAML 片段整体缩进 8 个空格，便于在测试里拼接 capture 列表。
func indentYAML(block string) string {
	lines := strings.Split(strings.TrimRight(block, "\n"), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines[i] = "        " + line
	}
	return strings.Join(lines, "\n") + "\n"
}

// TestAssertScopeDefaultRoundSkipsAssert 验证 default 轮在默认 first 下不执行 input.assert。
// 变异点：去掉 runInputAssert 里的 !IsDefault 判断 ⇒ 本用例必红。
func TestAssertScopeDefaultRoundSkipsAssert(t *testing.T) {
	// 只有 default 轮：output_count=0 也由它兜底。若 first 下仍执行断言，
	// 这个没有 guard 的请求就会失败（这正是要守住的边界）。
	script := `version: 1
id: api
rounds:
  - default: true
    input:
      assert:
        - key: request.body
          op: contains
          expected: guard
    output: {content: fallback}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	body, err := runOpenAI(t, executor, "api", openaiBody(0))
	if err != nil {
		t.Fatalf("default round must not run input.assert under assert_scope: first: %v", err)
	}
	if !strings.Contains(body, "fallback") {
		t.Fatalf("expected the default round to answer, got %q", body)
	}

	everyScript := strings.Replace(script, "    input:", "    input:\n      assert_scope: every", 1)
	executor = newExecutor(t, "", map[string]string{"api.yaml": everyScript})
	if _, err := runOpenAI(t, executor, "api", openaiBody(0)); err == nil {
		t.Fatal("assert_scope: every must run the assertion on a default round too")
	}
}

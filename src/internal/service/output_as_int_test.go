package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexazhou/llm_mock_server/internal/constants"
	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件锁定「类型转换在构建输出（值引用 SystemKeyRef）时做」的口径：
// input.capture 只负责提取（正则一律产字符串，直取保留原类型），as: int 写在
// 输出侧 {var: …} / {key: …} 引用上，命中值在 prepare 阶段转成 JSON 整数。

// asIntRequest 走完整请求链路（协议解析 → 捕获 → round 定位 → output prepare →
// 非流式编码），返回响应体原文或框架错误。
func asIntRequest(t *testing.T, executor *Executor, target, body string) (string, *model.FrameworkError) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	execution, ferr := executor.Execute(rec, req, "probe", constants.ProtocolOpenAI)
	if ferr != nil {
		return "", ferr
	}
	defer execution.Release()
	outcome := WriteOutput(rec, req, execution.Prepared)
	execution.Finish(outcome)
	return rec.Body.String(), nil
}

// asIntExecutor 用单剧本夹具构造 executor。
func asIntExecutor(t *testing.T, script string) *Executor {
	t.Helper()
	return newExecutor(t, "", map[string]string{"probe.yaml": script})
}

// asIntMessage 取 OpenAI 非流式响应里 assistant 消息的 content 与 arguments 原文。
func asIntMessage(t *testing.T, body string) (content string, arguments []string) {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatalf("decode response: %v (%s)", err, body)
	}
	message := decoded["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if text, ok := message["content"].(string); ok {
		content = text
	}
	if calls, ok := message["tool_calls"].([]any); ok {
		for _, call := range calls {
			function := call.(map[string]any)["function"].(map[string]any)
			arguments = append(arguments, function["arguments"].(string))
		}
	}
	return content, arguments
}

// asIntProbeBody 的请求正文里带 jobId 文本，供 capture 正则提取。
const asIntProbeBody = `{"model":"m","messages":[{"role":"user","content":"roomName: 小马哥 jobId: 2481"}]}`

// TestOutputAsIntConvertsCapturedStringToJSONInteger 锁定核心行为：同一条捕获
// 变量在 arguments 里经 as: int 变成裸数字，同时在 content 里仍是字符串。
func TestOutputAsIntConvertsCapturedStringToJSONInteger(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (\d+)'
    output:
      content: { var: job_id }
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: int }
`
	executor := asIntExecutor(t, script)
	body, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions", asIntProbeBody)
	if ferr != nil {
		t.Fatalf("request failed: %v", ferr)
	}
	content, arguments := asIntMessage(t, body)
	if content != "2481" {
		t.Fatalf("content must stay a string: %q", content)
	}
	if len(arguments) != 1 || arguments[0] != `{"job_id":2481}` {
		t.Fatalf("arguments must carry a bare JSON integer, got %v", arguments)
	}
	// 捕获阶段不做转换：请求记录里的 vars 仍是字符串。
	records := executor.Capture.List()
	if len(records) == 0 {
		t.Fatal("request record must be captured")
	}
	if got := records[len(records)-1].Vars["job_id"]; got != "2481" {
		t.Fatalf("capture vars must keep the raw string, got %#v", got)
	}
}

// TestOutputAsIntMixedMultiVarCapture 锁定多值捕获混类型：同一条正则抓到的
// string 与数字串各按使用处取类型，不再一刀切。
func TestOutputAsIntMixedMultiVarCapture(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - key: request.body
          regex: 'roomName: (\S+) jobId: (\d+)'
          vars: [room, job_id]
    output:
      tool_calls:
        - name: send_chat_msg
          arguments:
            room_name: { var: room }
            job_id: { var: job_id, as: int }
`
	executor := asIntExecutor(t, script)
	body, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions", asIntProbeBody)
	if ferr != nil {
		t.Fatalf("request failed: %v", ferr)
	}
	_, arguments := asIntMessage(t, body)
	want := `{"job_id":2481,"room_name":"小马哥"}`
	if len(arguments) != 1 || arguments[0] != want {
		t.Fatalf("mixed capture arguments = %v, want %s", arguments, want)
	}
}

// TestOutputAsIntNormalisesIntegerText 锁定整数字面规范：007 → 7、-12 → -12、
// +3 → 3；直取到的 JSON 数字原样是整数。
func TestOutputAsIntNormalisesIntegerText(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: padded
          key: request.body
          regex: 'padded=([-+0-9]+)'
        - name: negative
          key: request.body
          regex: 'negative=(-?\d+)'
        - name: signed
          key: request.body
          regex: 'signed=(\+\d+)'
        - name: number
          key: request.json_body
          path: $.n
    output:
      tool_calls:
        - name: finish_job
          arguments:
            padded: { var: padded, as: int }
            negative: { var: negative, as: int }
            signed: { var: signed, as: int }
            number: { var: number, as: int }
`
	executor := asIntExecutor(t, script)
	request := `{"model":"m","messages":[],"n":7,"echo":"padded=007 negative=-12 signed=+3"}`
	body, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions", request)
	if ferr != nil {
		t.Fatalf("request failed: %v", ferr)
	}
	_, arguments := asIntMessage(t, body)
	want := `{"negative":-12,"number":7,"padded":7,"signed":3}`
	if len(arguments) != 1 || arguments[0] != want {
		t.Fatalf("normalised arguments = %v, want %s", arguments, want)
	}
}

// TestOutputAsIntOnVarPathAndKey 锁定 path 子句与系统 key 直读都支持 as: int。
func TestOutputAsIntOnVarPathAndKey(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: gate
          key: request.json_body
          path: $.gate
    output:
      tool_calls:
        - name: finish_job
          arguments:
            from_var: { var: gate, path: $.job_id, as: int }
            from_key: { key: request.json_body, path: $.limit, as: int }
`
	executor := asIntExecutor(t, script)
	request := `{"model":"m","messages":[],"gate":{"job_id":"2481"},"limit":20}`
	body, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions", request)
	if ferr != nil {
		t.Fatalf("request failed: %v", ferr)
	}
	_, arguments := asIntMessage(t, body)
	want := `{"from_key":20,"from_var":2481}`
	if len(arguments) != 1 || arguments[0] != want {
		t.Fatalf("path/key arguments = %v, want %s", arguments, want)
	}
}

// TestOutputAsIntOnKeyQuery 锁定 request.query 这类天然是字符串的来源也可转整数。
func TestOutputAsIntOnKeyQuery(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - output:
      tool_calls:
        - name: list_jobs
          arguments:
            limit: { key: request.query, field: limit, as: int }
            raw: { key: request.query, field: limit }
`
	executor := asIntExecutor(t, script)
	body, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions?limit=20",
		`{"model":"m","messages":[]}`)
	if ferr != nil {
		t.Fatalf("request failed: %v", ferr)
	}
	_, arguments := asIntMessage(t, body)
	want := `{"limit":20,"raw":"20"}`
	if len(arguments) != 1 || arguments[0] != want {
		t.Fatalf("query arguments = %v, want %s", arguments, want)
	}
}

// TestOutputAsIntMissingUsesDefault 锁定缺失时用 default：default 本身必须已经是
// 整数（直接原样返回，不再经 as 转换）；没写 default 时保持既有缺失报错。
func TestOutputAsIntMissingUsesDefault(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (\d+)'
    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: int, default: 20 }
`
	executor := asIntExecutor(t, script)
	// 正则未命中 ⇒ 变量没绑定 ⇒ 走 default。
	body, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"no marker"}]}`)
	if ferr != nil {
		t.Fatalf("missing value with default must succeed: %v", ferr)
	}
	_, arguments := asIntMessage(t, body)
	if len(arguments) != 1 || arguments[0] != `{"job_id":20}` {
		t.Fatalf("default arguments = %v, want {\"job_id\":20}", arguments)
	}

	noDefault := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (\d+)'
    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: int }
`
	executor = asIntExecutor(t, noDefault)
	_, ferr = asIntRequest(t, executor, "/mock/probe/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"no marker"}]}`)
	if ferr == nil || ferr.Code != model.CodeOutputPrepareError {
		t.Fatalf("missing value without default must fail prepare, got %v", ferr)
	}
	if !strings.Contains(ferr.Message, `capture variable "job_id" is not present in this request and has no default`) {
		t.Fatalf("unexpected missing message: %q", ferr.Message)
	}
}

// TestOutputAsIntNullValueIsRejected 锁定 null 是一个值而不是缺失：path 命中 null
// 时 default 不生效，直接报类型转换错误。
func TestOutputAsIntNullValueIsRejected(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - output:
      tool_calls:
        - name: finish_job
          arguments:
            from_var: { key: request.json_body, path: $.gate, as: int, default: 20 }
`
	executor := asIntExecutor(t, script)
	_, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions",
		`{"model":"m","messages":[],"gate":null}`)
	if ferr == nil || ferr.Code != model.CodeOutputPrepareError || ferr.Status != 500 {
		t.Fatalf("null value must fail prepare with 500, got %v", ferr)
	}
	if !strings.Contains(ferr.Message, "is not present in the request and has no default") {
		// $gate 命中但值为 null：Key.Read 把 null 当「命中了 null 值」返回，转换失败。
		if !strings.Contains(ferr.Message, "null value cannot be converted to an integer (as: int)") {
			t.Fatalf("unexpected null message: %q", ferr.Message)
		}
	}
}

// TestOutputAsIntRejectsInvalidValues 锁定非法值不静默变 0、不回退字符串：
// 统一 500 mock_output_prepare_error，message 点名来源/原值/目标类型，details 齐备。
func TestOutputAsIntRejectsInvalidValues(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (.*)"'
    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: int }
`
	cases := []struct {
		name    string
		text    string
		message string
		value   string
	}{
		{"non_numeric", "3x", `"3x" is not a base-10 integer (as: int)`, "3x"},
		{"fraction", "3.5", `"3.5" is not a base-10 integer (as: int)`, "3.5"},
		{"scientific", "1e5", `"1e5" is not a base-10 integer (as: int)`, "1e5"},
		{"range", "99999999999999999999", `"99999999999999999999" is out of range for a 64-bit integer (as: int)`, "99999999999999999999"},
		{"empty", "", `"" is not a base-10 integer (as: int)`, ""},
	}
	for _, tc := range cases {
		executor := asIntExecutor(t, script)
		body := `{"model":"m","messages":[{"role":"user","content":"jobId: ` + tc.text + `"}]}`
		_, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions", body)
		if ferr == nil || ferr.Code != model.CodeOutputPrepareError || ferr.Status != 500 {
			t.Fatalf("%s: expected 500 mock_output_prepare_error, got %v", tc.name, ferr)
		}
		if !strings.Contains(ferr.Message, `variable "job_id": `+tc.message) {
			t.Fatalf("%s: message = %q, want it to contain %q", tc.name, ferr.Message, tc.message)
		}
		if ferr.Details["variable"] != "job_id" || ferr.Details["value"] != tc.value || ferr.Details["as"] != "int" {
			t.Fatalf("%s: details = %#v", tc.name, ferr.Details)
		}
	}
}

// TestOutputAsIntRejectsNonScalarValues 锁定布尔、对象、数组一律不能转整数。
func TestOutputAsIntRejectsNonScalarValues(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: job_id
          key: request.json_body
          path: $.job_id
    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: int }
`
	cases := []struct {
		name   string
		value  string
		raw    string
		reason string
	}{
		{"boolean", `true`, "true", "boolean value cannot be converted to an integer (as: int)"},
		{"object", `{"n":1}`, "object", "object value cannot be converted to an integer (as: int)"},
		{"array", `[1,2]`, "array", "array value cannot be converted to an integer (as: int)"},
	}
	for _, tc := range cases {
		executor := asIntExecutor(t, script)
		body := `{"model":"m","messages":[],"job_id":` + tc.value + `}`
		_, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions", body)
		if ferr == nil || ferr.Code != model.CodeOutputPrepareError {
			t.Fatalf("%s: expected mock_output_prepare_error, got %v", tc.name, ferr)
		}
		if !strings.Contains(ferr.Message, tc.reason) {
			t.Fatalf("%s: message = %q, want %q", tc.name, ferr.Message, tc.reason)
		}
		if ferr.Details["value"] != tc.raw || ferr.Details["variable"] != "job_id" || ferr.Details["as"] != "int" {
			t.Fatalf("%s: details = %#v", tc.name, ferr.Details)
		}
	}
}

// TestOutputAsIntKeyErrorDetails 锁定系统 key 来源的转换错误点名 key 文本并带 details。
func TestOutputAsIntKeyErrorDetails(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - output:
      tool_calls:
        - name: list_jobs
          arguments:
            limit: { key: request.json_body, path: $.limit, as: int }
`
	executor := asIntExecutor(t, script)
	_, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions",
		`{"model":"m","messages":[],"limit":"3x"}`)
	if ferr == nil || ferr.Code != model.CodeOutputPrepareError {
		t.Fatalf("expected mock_output_prepare_error, got %v", ferr)
	}
	if !strings.Contains(ferr.Message, `system key request.json_body($.limit): "3x" is not a base-10 integer (as: int)`) {
		t.Fatalf("unexpected key message: %q", ferr.Message)
	}
	if !strings.HasPrefix(ferr.Message, "tool_calls[0].arguments: limit: ") {
		t.Fatalf("message must name the argument path: %q", ferr.Message)
	}
	if ferr.Details["key"] != "request.json_body($.limit)" || ferr.Details["value"] != "3x" || ferr.Details["as"] != "int" {
		t.Fatalf("details = %#v", ferr.Details)
	}
	if _, has := ferr.Details["variable"]; has {
		t.Fatalf("key reference must not report a variable: %#v", ferr.Details)
	}
}

// TestOutputAsIntInUnselectedBranchDoesNotFail 锁定转换不在 capture 阶段提前引爆：
// 使用坏值的 output 分支没被 when 选中时请求必须成功。
func TestOutputAsIntInUnselectedBranchDoesNotFail(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (\w+)'
    outputs:
      - when:
          - key: request.count
            op: eq
            expected: 2
        tool_calls:
          - name: finish_job
            arguments:
              job_id: { var: job_id, as: int }
      - content: fallback
`
	executor := asIntExecutor(t, script)
	request := `{"model":"m","messages":[{"role":"user","content":"jobId: 3x"}]}`
	// 第 1 次请求：count=1，坏值分支未被选中 ⇒ 不报错。
	body, ferr := asIntRequest(t, executor, "/mock/probe/v1/chat/completions", request)
	if ferr != nil {
		t.Fatalf("unselected branch must not fail the request: %v", ferr)
	}
	if content, _ := asIntMessage(t, body); content != "fallback" {
		t.Fatalf("content = %q, want fallback", content)
	}
	// 第 2 次请求：count=2，命中坏值分支 ⇒ 才报转换错误。
	_, ferr = asIntRequest(t, executor, "/mock/probe/v1/chat/completions", request)
	if ferr == nil || ferr.Code != model.CodeOutputPrepareError {
		t.Fatalf("selected branch must fail prepare, got %v", ferr)
	}
	if !strings.Contains(ferr.Message, `"3x" is not a base-10 integer (as: int)`) {
		t.Fatalf("unexpected message: %q", ferr.Message)
	}
}

// TestLoadRejectsUnsupportedAsValue 锁定 as 取值白名单在加载期生效。
func TestLoadRejectsUnsupportedAsValue(t *testing.T) {
	for _, as := range []string{"float", "string", "bool", "INT"} {
		script := `version: 1
id: probe
rounds:
  - output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: ` + as + ` }
`
		_, err := Load(writeFixture(t, "", map[string]string{"probe.yaml": script}))
		if err == nil {
			t.Fatalf("as: %s must fail the load", as)
		}
		if !strings.Contains(err.Error(), `as: only "int" is supported, got "`+as+`"`) {
			t.Fatalf("as: %s error = %v", as, err)
		}
	}
	// 非字符串与空串同样不是合法取值（YAML 层就拒绝）。
	for name, as := range map[string]string{"empty": `""`, "number": "3", "bool": "true"} {
		script := `version: 1
id: probe
rounds:
  - output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: ` + as + ` }
`
		_, err := Load(writeFixture(t, "", map[string]string{"probe.yaml": script}))
		if err == nil || !strings.Contains(err.Error(), `system key reference field "as" must be a non-empty string`) {
			t.Fatalf("%s as must be rejected: %v", name, err)
		}
	}
}

// TestLoadRejectsAsIntInStringSlots 锁定纯字符串槽位在加载期就拒绝 as: int。
func TestLoadRejectsAsIntInStringSlots(t *testing.T) {
	scripts := map[string]string{
		"content": `version: 1
id: probe
rounds:
  - output:
      content: { var: job_id, as: int }
`,
		"reasoning": `version: 1
id: probe
rounds:
  - output:
      content: ok
      reasoning: { var: job_id, as: int }
`,
		"error_message": `version: 1
id: probe
rounds:
  - output:
      error:
        type: invalid_request_error
        message: { var: job_id, as: int }
`,
		"error_param": `version: 1
id: probe
rounds:
  - output:
      error:
        type: invalid_request_error
        message: bad
        param: { var: job_id, as: int }
`,
	}
	for name, script := range scripts {
		_, err := Load(writeFixture(t, "", map[string]string{"probe.yaml": script}))
		if err == nil {
			t.Fatalf("%s: as: int in a string slot must fail the load", name)
		}
		if !strings.Contains(err.Error(), "as: int is not allowed here: this field requires a string") {
			t.Fatalf("%s: error = %v", name, err)
		}
	}
}

// TestLoadRejectsAsIntWithNonIntegerDefault 锁定 as: int 与 default 的类型对齐。
func TestLoadRejectsAsIntWithNonIntegerDefault(t *testing.T) {
	cases := []struct {
		name    string
		def     string
		message string
	}{
		{"string", `"none"`, `got none`},
		{"fraction", `1.5`, `got 1.5`},
		{"boolean", `true`, `got true`},
		{"object", `{a: 1}`, `got object`},
	}
	for _, tc := range cases {
		script := `version: 1
id: probe
rounds:
  - output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id, as: int, default: ` + tc.def + ` }
`
		_, err := Load(writeFixture(t, "", map[string]string{"probe.yaml": script}))
		if err == nil {
			t.Fatalf("%s: non-integer default must fail the load", tc.name)
		}
		if !strings.Contains(err.Error(), "default: with as: int the default must be an integer, "+tc.message) {
			t.Fatalf("%s: error = %v", tc.name, err)
		}
	}
}

// TestLoadRejectsAsInUsage 锁定 config.usage 不接受 as: int（那里只接受数字或系统 key）。
func TestLoadRejectsAsInUsage(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - output:
      config:
        usage:
          input_tokens: { key: request.query, field: n, as: int }
      content: ok
`
	_, err := Load(writeFixture(t, "", map[string]string{"probe.yaml": script}))
	if err == nil || !strings.Contains(err.Error(), "as: int is not supported in usage") {
		t.Fatalf("usage with as: int must be rejected: %v", err)
	}
}

// TestLoadRejectsAsInCapture 锁定 input.capture 不再接受 as 字段（转换已移到输出侧）。
func TestLoadRejectsAsInCapture(t *testing.T) {
	script := `version: 1
id: probe
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (\d+)'
          as: int
    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: { var: job_id }
`
	_, err := Load(writeFixture(t, "", map[string]string{"probe.yaml": script}))
	if err == nil {
		t.Fatal("as in input.capture must fail the load")
	}
	if !strings.Contains(err.Error(), "as") {
		t.Fatalf("error must mention the unknown as field: %v", err)
	}
}

// TestCompiledTextAsIntResolveMatrix 直接驱动编译结果，锁定 default 不经二次转换、
// 缺失与命中的取值顺序。
func TestCompiledTextAsIntResolveMatrix(t *testing.T) {
	compile := func(yamlText string) *CompiledText {
		t.Helper()
		node := parseValueNode(t, yamlText)
		textValue, ok, err := asOutputValueRef(node)
		if err != nil || !ok {
			t.Fatalf("fixture must be a value reference: ok=%v err=%v", ok, err)
		}
		compiled, err := compileTextValue(textValue, false)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		return compiled
	}
	compiled := compile("key: request.json_body\npath: $.n\nas: int\ndefault: 20\n")
	ctx := newValueContext(t, `{"n": "42"}`)
	value, err := compiled.Resolve(ctx)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if number, ok := value.(utils.Number); !ok || string(number) != "42" {
		t.Fatalf("hit value must be utils.Number(42), got %#v", value)
	}
	// 缺失 ⇒ 直接返回 default（已是 utils.Number）。
	ctx = newValueContext(t, `{}`)
	value, err = compiled.Resolve(ctx)
	if err != nil {
		t.Fatalf("resolve missing: %v", err)
	}
	if number, ok := value.(utils.Number); !ok || string(number) != "20" {
		t.Fatalf("default must be utils.Number(20), got %#v", value)
	}
}

// TestInjectResponseSupportsAsInt 锁定动态注入的响应走同一套编译与求值：
// {key: …, as: int} 生效，非法 as 取值与字符串槽位上的 as: int 在 push 时被拒。
func TestInjectResponseSupportsAsInt(t *testing.T) {
	executor, _ := newInjectExecutor(t, "")
	raw := `{"content":"ok","tool_calls":[{"name":"finish_job","arguments":{"job_id":{"key":"request.json_body","path":"$.n","as":"int"}}}]}`
	output, ferr := CompileInjectedResponse(executor.Loaded, "inj", 0, []byte(raw))
	if ferr != nil {
		t.Fatalf("compile injected response: %v", ferr)
	}
	ctx := newValueContext(t, `{"n":"42"}`)
	ctx.Protocol = constants.ProtocolOpenAI
	ctx.ScriptID = "inj"
	prepared, ferr := PrepareOutput(ctx, output, executor.Loaded.Resolved.MaxOutputBytes)
	if ferr != nil {
		t.Fatalf("prepare injected response: %v", ferr)
	}
	if len(prepared.ToolCalls) != 1 || string(prepared.ToolCalls[0].Arguments) != `{"job_id":42}` {
		t.Fatalf("injected arguments = %s", prepared.ToolCalls[0].Arguments)
	}
	// 非法 as 取值：push 时当场 400 mock_inject_invalid。
	bad := `{"content":"ok","tool_calls":[{"name":"finish_job","arguments":{"job_id":{"key":"request.json_body","path":"$.n","as":"float"}}}]}`
	_, ferr = CompileInjectedResponse(executor.Loaded, "inj", 0, []byte(bad))
	if ferr == nil || ferr.Code != model.CodeInjectInvalid || ferr.Status != 400 {
		t.Fatalf("injected as: float must be rejected with 400, got %v", ferr)
	}
	if !strings.Contains(ferr.Message, `as: only "int" is supported, got "float"`) {
		t.Fatalf("unexpected inject error: %q", ferr.Message)
	}
	// 纯字符串槽位（content）上的 as: int 同样在 push 时被拒。
	badContent := `{"content":{"key":"request.json_body","path":"$.n","as":"int"}}`
	_, ferr = CompileInjectedResponse(executor.Loaded, "inj", 0, []byte(badContent))
	if ferr == nil || ferr.Code != model.CodeInjectInvalid {
		t.Fatalf("injected content with as: int must be rejected, got %v", ferr)
	}
	if !strings.Contains(ferr.Message, "as: int is not allowed here") {
		t.Fatalf("unexpected inject content error: %q", ferr.Message)
	}
}

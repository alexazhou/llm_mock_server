package service

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件覆盖 capture 的 `as: int`：把正则/直取得到的数字串转成整数（JSON number），
// 供 integer 类型的工具参数使用；缺省不写 as 时行为与之前完全一致（仍是字符串）。

// captureIntScript 返回一个把 job_id 放进工具参数 argument 的剧本。
func captureIntScript(asLine string) string {
	return `version: 1
id: api
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (\S+)'
` + asLine + `    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: {var: job_id}
`
}

// TestCaptureAsIntProducesJSONNumber 验证 as: int 让工具参数里的 job_id 是裸数字。
func TestCaptureAsIntProducesJSONNumber(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"api.yaml": captureIntScript("          as: int\n")})
	body, err := runOpenAI(t, executor, "api", captureBody(`jobId: 3 `))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, `\"job_id\":3`) {
		t.Fatalf("body %q must carry job_id as a JSON number", body)
	}
	if strings.Contains(body, `\"job_id\":\"3\"`) {
		t.Fatalf("body %q must not carry job_id as a string", body)
	}
	// 诊断面：vars 里是 utils.Number，序列化后是裸数字。
	records := executor.Capture.List()
	vars := records[len(records)-1].Vars
	number, ok := vars["job_id"].(utils.Number)
	if !ok || string(number) != "3" {
		t.Fatalf("vars[job_id] = %#v, want utils.Number(\"3\")", vars["job_id"])
	}
	encoded, err := json.Marshal(vars["job_id"])
	if err != nil || string(encoded) != "3" {
		t.Fatalf("marshal vars[job_id] = %q (err %v), want 3", encoded, err)
	}
}

// TestCaptureWithoutAsKeepsString 验证不写 as 时向后兼容：job_id 仍是字符串。
func TestCaptureWithoutAsKeepsString(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"api.yaml": captureIntScript("")})
	body, err := runOpenAI(t, executor, "api", captureBody(`jobId: 3 `))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, `\"job_id\":\"3\"`) {
		t.Fatalf("body %q must keep job_id as a string when as is omitted", body)
	}
	records := executor.Capture.List()
	if got := records[len(records)-1].Vars["job_id"]; got != "3" {
		t.Fatalf("vars[job_id] = %#v, want string \"3\"", got)
	}
}

// TestCaptureAsIntNormalisesIntegerText 验证负数、前导零被规范化成整数。
func TestCaptureAsIntNormalisesIntegerText(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"api.yaml": captureIntScript("          as: int\n")})
	for _, tc := range []struct {
		text string
		want string
	}{
		{text: "-12", want: `\"job_id\":-12`},
		{text: "007", want: `\"job_id\":7`},
	} {
		body, err := runOpenAI(t, executor, "api", captureBody(`jobId: `+tc.text+` `))
		if err != nil {
			t.Fatalf("execute(%s): %v", tc.text, err)
		}
		if !strings.Contains(body, tc.want) {
			t.Fatalf("jobId %s: body %q does not contain %q", tc.text, body, tc.want)
		}
	}
}

// TestCaptureAsIntMultiVars 验证多值形态下每个变量都是整数。
func TestCaptureAsIntMultiVars(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - vars: [job, room]
          key: request.body
          regex: 'jobId: (\d+) roomId: (\d+)'
          as: int
    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: {var: job}
            room_id: {var: room}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	body, err := runOpenAI(t, executor, "api", captureBody(`jobId: 42 roomId: 7 `))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, `\"job_id\":42`) || !strings.Contains(body, `\"room_id\":7`) {
		t.Fatalf("body %q must carry both variables as numbers", body)
	}
}

// TestCaptureAsIntDirectValue 验证直取形态（无 regex）也能用 as: int：
// 请求里是数字串时转整数，本来已是整数时保持整数。
func TestCaptureAsIntDirectValue(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: num
          key: request.json_body
          path: $.n
          as: int
    output:
      tool_calls:
        - name: echo
          arguments:
            n: {var: num}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	for _, payload := range []string{`"n":"7"`, `"n":7`} {
		body, err := runOpenAI(t, executor, "api", `{"model":"m",`+payload+`,"messages":[{"role":"user","content":"x"}]}`)
		if err != nil {
			t.Fatalf("execute(%s): %v", payload, err)
		}
		if !strings.Contains(body, `\"n\":7`) {
			t.Fatalf("payload %s: body %q must carry n as a number", payload, body)
		}
	}
}

// TestCaptureAsIntOptionalGroupMissing 验证可选组未参与时仍是 missing：
// 不报转换错，由使用处的 default 兜底。
func TestCaptureAsIntOptionalGroupMissing(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (?:(\d+);)?'
          as: int
    output:
      tool_calls:
        - name: finish_job
          arguments:
            job_id: {var: job_id, default: 0}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	body, err := runOpenAI(t, executor, "api", captureBody(`nothing here `))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, `\"job_id\":0`) {
		t.Fatalf("body %q must fall back to default 0", body)
	}
	records := executor.Capture.List()
	if _, ok := records[len(records)-1].Vars["job_id"]; ok {
		t.Fatalf("vars must not bind job_id when the group did not participate: %#v", records[len(records)-1].Vars)
	}
}

// TestCaptureAsIntRegexMissUsesDefault 验证整条正则没命中（capture 未取到值）时：
// 有 default 就用 default（不报转换错），没 default 保持既有缺失报错语义。
func TestCaptureAsIntRegexMissUsesDefault(t *testing.T) {
	withDefault := `version: 1
id: api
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
            job_id: {var: job_id, default: 0}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": withDefault})
	body, err := runOpenAI(t, executor, "api", captureBody(`no id here`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(body, `\"job_id\":0`) {
		t.Fatalf("default must be used when the capture regex misses, got %q", body)
	}
	if strings.Contains(body, `\"job_id\":\"0\"`) {
		t.Fatalf("default 0 written as literal must stay a number in JSON, got %q", body)
	}

	withoutDefault := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: job_id
          key: request.body
          regex: 'jobId: (\d+)'
          as: int
    output:
      content: {var: job_id}
`
	executor = newExecutor(t, "", map[string]string{"api.yaml": withoutDefault})
	_, err = runOpenAI(t, executor, "api", captureBody(`no id here`))
	if err == nil {
		t.Fatal("expected an error when a captured variable is missing without default")
	}
	if !strings.Contains(err.Error(), `capture variable "job_id" is not present`) {
		t.Fatalf("error %q must keep the existing missing-variable message", err.Error())
	}
}

// TestCaptureAsIntRejectsNonInteger 验证非法值明确报错（不静默变 0、不回退字符串）。
func TestCaptureAsIntRejectsNonInteger(t *testing.T) {
	executor := newExecutor(t, "", map[string]string{"api.yaml": captureIntScript("          as: int\n")})
	cases := []struct {
		text string
		want string
	}{
		{text: "3x", want: `"3x" is not a base-10 integer`},
		{text: "3.5", want: `"3.5" is not a base-10 integer`},
		{text: "99999999999999999999", want: `is out of range for a 64-bit integer`},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/mock/api/v1/chat/completions",
			bytes.NewBufferString(captureBody(`jobId: `+tc.text+` `)))
		execution, ferr := executor.Execute(rec, request, "api", "openai")
		if ferr == nil {
			if execution != nil {
				execution.Release()
			}
			t.Fatalf("jobId %s: expected a framework error", tc.text)
		}
		if ferr.Code != "mock_output_prepare_error" {
			t.Fatalf("code = %s, want mock_output_prepare_error", ferr.Code)
		}
		if !strings.Contains(ferr.Message, `capture variable "job_id"`) || !strings.Contains(ferr.Message, tc.want) ||
			!strings.Contains(ferr.Message, "(as: int)") {
			t.Fatalf("message %q must name the variable, the offending value and as: int", ferr.Message)
		}
		if ferr.Details["variable"] != "job_id" || ferr.Details["as"] != "int" || ferr.Details["value"] != tc.text {
			t.Fatalf("details = %#v", ferr.Details)
		}
		if !strings.Contains(ferr.Details["error"].(string), `capture variable "job_id"`) {
			t.Fatalf("details.error = %v", ferr.Details["error"])
		}
	}
}

// TestCaptureAsIntRejectsNonScalarValue 验证直取到对象/布尔时 as: int 明确报错。
func TestCaptureAsIntRejectsNonScalarValue(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - input:
      capture:
        - name: payload
          key: request.json_body
          path: $.obj
          as: int
    output:
      content: done
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mock/api/v1/chat/completions",
		bytes.NewBufferString(`{"model":"m","obj":{"a":1},"messages":[{"role":"user","content":"x"}]}`))
	_, ferr := executor.Execute(rec, request, "api", "openai")
	if ferr == nil {
		t.Fatal("expected a framework error for an object captured with as: int")
	}
	if ferr.Code != "mock_output_prepare_error" ||
		!strings.Contains(ferr.Message, `capture variable "payload"`) ||
		!strings.Contains(ferr.Message, "object value cannot be converted to an integer") {
		t.Fatalf("error = %s: %s", ferr.Code, ferr.Message)
	}
}

// TestCaptureAsRejectsUnknownValue 验证 as 只接受 int，写别的值加载期就报错。
func TestCaptureAsRejectsUnknownValue(t *testing.T) {
	cases := []struct {
		as      string
		wantMsg string
	}{
		{as: "string", wantMsg: `capture only accepts as: int, got "string"`},
		{as: "float", wantMsg: `capture only accepts as: int, got "float"`},
	}
	for _, tc := range cases {
		script := captureIntScript("          as: " + tc.as + "\n")
		_, err := Load(writeFixture(t, "", map[string]string{"api.yaml": script}))
		if err == nil {
			t.Fatalf("as: %s must be rejected at load time", tc.as)
		}
		if !strings.Contains(err.Error(), tc.wantMsg) {
			t.Fatalf("as: %s error = %v, want message containing %q", tc.as, err, tc.wantMsg)
		}
	}
}

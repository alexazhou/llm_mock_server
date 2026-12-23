package service

import (
	"strings"
	"testing"

	"github.com/alexazhou/llm_mock_server/internal/constants"
)

// TestWaitSignalStepCompile 覆盖 wait.signal 的加载期校验与编译结果。
func TestWaitSignalStepCompile(t *testing.T) {
	ef := effectiveWithStatus(t, 200, constants.StreamFalse)

	t.Run("signal and duration are mutually exclusive", func(t *testing.T) {
		_, err := CompileSteps("rounds[0].output", decodeOutput(t, `
content: hi
steps:
  - op: wait
    signal: gate
    duration: 1s
  - op: send
  - op: end
`), ef)
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutual exclusion error, got %v", err)
		}
	})

	invalid := []struct {
		name    string
		steps   string
		wantMsg string
	}{
		{
			name:    "invalid signal name",
			steps:   "  - op: wait\n    signal: 1gate\n    timeout: 1s\n  - op: send\n  - op: end\n",
			wantMsg: "invalid signal name",
		},
		{
			name:    "signal without timeout must be last",
			steps:   "  - op: wait\n    signal: gate\n  - op: send\n  - op: end\n",
			wantMsg: "wait.signal without timeout must be the last step",
		},
		{
			name:    "cannot terminate with a bounded signal wait",
			steps:   "  - op: send\n  - op: wait\n    signal: gate\n    timeout: 1s\n",
			wantMsg: "steps must end with end",
		},
		{
			name:    "on_timeout requires timeout",
			steps:   "  - op: wait\n    signal: gate\n    on_timeout: abort\n  - op: send\n  - op: end\n",
			wantMsg: "wait.on_timeout requires wait.timeout",
		},
		{
			name:    "invalid on_timeout",
			steps:   "  - op: wait\n    signal: gate\n    timeout: 1s\n    on_timeout: retry\n  - op: send\n  - op: end\n",
			wantMsg: "wait.on_timeout must be",
		},
		{
			name:    "payload without signal",
			steps:   "  - op: wait\n    duration: 1s\n    payload: p\n  - op: send\n  - op: end\n",
			wantMsg: "require wait.signal",
		},
		{
			name:    "timeout without signal",
			steps:   "  - op: wait\n    duration: 1s\n    timeout: 1s\n  - op: send\n  - op: end\n",
			wantMsg: "require wait.signal",
		},
		{
			name:    "payload must be a valid variable name",
			steps:   "  - op: wait\n    signal: gate\n    payload: 1p\n    timeout: 1s\n  - op: send\n  - op: end\n",
			wantMsg: "invalid variable name",
		},
		{
			name:    "timeout must be positive",
			steps:   "  - op: wait\n    signal: gate\n    timeout: 0s\n  - op: send\n  - op: end\n",
			wantMsg: "wait.timeout must be a positive duration",
		},
		{
			name:    "signal wait rejects send fields",
			steps:   "  - op: wait\n    signal: gate\n    timeout: 1s\n    source: output\n  - op: send\n  - op: end\n",
			wantMsg: "wait only accepts duration or signal",
		},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := CompileSteps("rounds[0].output",
				decodeOutput(t, "content: hi\nsteps:\n"+tt.steps), ef)
			if err == nil {
				t.Fatalf("expected rejection: %s", tt.steps)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantMsg)
			}
		})
	}

	t.Run("compiled fields", func(t *testing.T) {
		steps, err := CompileSteps("rounds[0].output", decodeOutput(t, `
content: hi
steps:
  - op: wait
    signal: gate_alice
    payload: gate
    timeout: 2s
    on_timeout: abort
  - op: send
  - op: end
`), ef)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		first := steps[0]
		if first.Signal != "gate_alice" || first.Payload != "gate" || !first.HasTimeout ||
			first.Timeout != int64(2e9) || first.OnTimeout != constants.WaitTimeoutAbort || first.Infinite {
			t.Fatalf("unexpected compiled wait step: %+v", first)
		}
	})

	t.Run("default on_timeout is continue", func(t *testing.T) {
		steps, err := CompileSteps("rounds[0].output", decodeOutput(t, `
content: hi
steps:
  - op: send
  - op: wait
    signal: gate
    timeout: 100ms
  - op: end
`), ef)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if steps[1].OnTimeout != constants.WaitTimeoutContinue || !steps[1].HasTimeout {
			t.Fatalf("unexpected wait step: %+v", steps[1])
		}
	})

	t.Run("unbounded signal wait as last step", func(t *testing.T) {
		steps, err := CompileSteps("rounds[0].output", decodeOutput(t, `
content: hi
steps:
  - op: send
  - op: wait
    signal: gate
`), ef)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if !steps[1].Infinite || steps[1].Signal != "gate" || steps[1].HasTimeout {
			t.Fatalf("unexpected wait step: %+v", steps[1])
		}
	})
}

// TestWaitSignalVariableRules 覆盖 payload 变量的加载期约束：重名、顺序与悬空引用。
func TestWaitSignalVariableRules(t *testing.T) {
	t.Run("payload collides with capture variable", func(t *testing.T) {
		script := `version: 1
id: collide
rounds:
  - input:
      capture:
        - name: gate
          key: request.body
          regex: '"gate":\s*"(\w+)"'
    output:
      content: hi
      steps:
        - op: wait
          signal: gate_alice
          payload: gate
          timeout: 1s
        - op: send
        - op: end
`
		_, err := Load(writeFixture(t, "", map[string]string{"collide.yaml": script}))
		if err == nil || !strings.Contains(err.Error(), "collides with a capture variable") {
			t.Fatalf("expected collision error, got %v", err)
		}
	})

	t.Run("payload after the first send is rejected", func(t *testing.T) {
		script := `version: 1
id: late-payload
rounds:
  - output:
      content: hi
      steps:
        - op: send
        - op: wait
          signal: gate_alice
          payload: gate
          timeout: 1s
        - op: end
`
		_, err := Load(writeFixture(t, "", map[string]string{"late.yaml": script}))
		if err == nil || !strings.Contains(err.Error(), "wait.payload must be bound before the first send step") {
			t.Fatalf("expected ordering error, got %v", err)
		}
	})

	t.Run("on_timeout abort after the first send is rejected", func(t *testing.T) {
		script := `version: 1
id: late-abort
rounds:
  - output:
      content: hi
      steps:
        - op: send
        - op: wait
          signal: gate_alice
          timeout: 1s
          on_timeout: abort
        - op: end
`
		_, err := Load(writeFixture(t, "", map[string]string{"late-abort.yaml": script}))
		if err == nil || !strings.Contains(err.Error(), `wait.on_timeout "abort" must be placed before the first send step`) {
			t.Fatalf("expected ordering error, got %v", err)
		}
	})

	t.Run("output may reference a payload variable", func(t *testing.T) {
		script := `version: 1
id: payload-ref
rounds:
  - output:
      content: hi
      tool_calls:
        - name: wait
          arguments:
            job_id: {var: gate, path: $.job_id}
      steps:
        - op: wait
          signal: gate_alice
          payload: gate
          timeout: 1s
        - op: send
        - op: end
`
		loaded, err := Load(writeFixture(t, "", map[string]string{"payload-ref.yaml": script}))
		if err != nil {
			t.Fatalf("payload variable must satisfy the dangling-reference check: %v", err)
		}
		compiled := loaded.Compiled["payload-ref"]
		arguments := compiled.Rounds[0].Outputs[0].ToolCalls[0].Arguments
		if arguments == nil {
			t.Fatal("arguments must be compiled")
		}
	})

	t.Run("duplicate payload names are rejected", func(t *testing.T) {
		script := `version: 1
id: dup-payload
rounds:
  - output:
      content: hi
      steps:
        - op: wait
          signal: gate_a
          payload: gate
          timeout: 1s
        - op: wait
          signal: gate_b
          payload: gate
          timeout: 1s
        - op: send
        - op: end
`
		_, err := Load(writeFixture(t, "", map[string]string{"dup-payload.yaml": script}))
		if err == nil || !strings.Contains(err.Error(), `duplicate wait.payload "gate"`) {
			t.Fatalf("expected duplicate payload error, got %v", err)
		}
	})
}

// TestCompileTextValueAcceptsVarPath 确认 {var: …} 允许带 path，且非法 path 在加载期报错。
func TestCompileTextValueAcceptsVarPath(t *testing.T) {
	script := `version: 1
id: var-path
rounds:
  - input:
      capture:
        - name: gate
          key: request.body
    output:
      content: hi
      tool_calls:
        - name: t
          arguments:
            job_id: {var: gate, path: $.job_id}
`
	loaded, err := Load(writeFixture(t, "", map[string]string{"var-path.yaml": script}))
	if err != nil {
		t.Fatalf("variable reference with path must compile: %v", err)
	}
	arguments := loaded.Compiled["var-path"].Rounds[0].Outputs[0].ToolCalls[0].Arguments
	if arguments == nil {
		t.Fatal("arguments must be compiled")
	}

	bad := `version: 1
id: var-bad-path
rounds:
  - input:
      capture:
        - name: gate
          key: request.body
    output:
      content: hi
      tool_calls:
        - name: t
          arguments:
            job_id: {var: gate, path: "$..job"}
`
	if _, err := Load(writeFixture(t, "", map[string]string{"bad.yaml": bad})); err == nil ||
		!strings.Contains(err.Error(), "recursive descent") {
		t.Fatalf("expected invalid path error, got %v", err)
	}
}

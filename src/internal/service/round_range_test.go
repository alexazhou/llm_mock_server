package service

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexazhou/llm_mock_server/internal/model"
)

// openaiBody 构造一次 openai 请求体，assistantTurns 决定协议解析出的 output_count。
func openaiBody(assistantTurns int) string {
	var b strings.Builder
	b.WriteString(`{"model":"m","messages":[{"role":"user","content":"start"}`)
	for i := 0; i < assistantTurns; i++ {
		b.WriteString(`,{"role":"assistant","content":"a"}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestParseRoundRange(t *testing.T) {
	tests := []struct {
		raw       string
		start     int
		end       int
		wantError string
	}{
		{raw: "3", start: 3, end: 3},
		{raw: "0", start: 0, end: 0},
		{raw: "3-5", start: 3, end: 5},
		{raw: "0-0", start: 0, end: 0},
		{raw: ">5", start: 6, end: -1},
		{raw: ">0", start: 1, end: -1},
		{raw: "6-", start: 6, end: -1},
		{raw: "", wantError: "range is empty"},
		{raw: "5-3", wantError: "end must not be smaller than start"},
		{raw: "3-3-3", wantError: "invalid range"},
		{raw: "-1", wantError: "invalid range"},
		{raw: ">-1", wantError: "invalid range"},
		{raw: "true", wantError: "invalid range"},
		{raw: "3.5", wantError: "invalid range"},
		{raw: " 3", wantError: "invalid range"},
	}
	for _, tt := range tests {
		start, end, err := parseRoundRange(tt.raw)
		if tt.wantError != "" {
			if err == nil {
				t.Fatalf("range %q: expected error, got [%d,%d]", tt.raw, start, end)
			}
			if !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("range %q: error %q does not contain %q", tt.raw, err.Error(), tt.wantError)
			}
			continue
		}
		if err != nil {
			t.Fatalf("range %q: unexpected error %v", tt.raw, err)
		}
		if start != tt.start || end != tt.end {
			t.Fatalf("range %q = [%d,%d], want [%d,%d]", tt.raw, start, end, tt.start, tt.end)
		}
	}
}

// TestLoadRejectsInvalidRanges 覆盖加载期必须拒绝的 range/default 写法。
func TestLoadRejectsInvalidRanges(t *testing.T) {
	tests := []struct {
		name    string
		rounds  string
		wantMsg string
	}{
		{
			name:    "overlap with explicit range",
			rounds:  "  - range: 0-2\n    output: {content: a}\n  - range: 2-4\n    output: {content: b}\n",
			wantMsg: "overlaps rounds[0]",
		},
		{
			name:    "overlap with sequential round",
			rounds:  "  - output: {content: a}\n  - range: 0\n    output: {content: b}\n",
			wantMsg: "overlaps rounds[0]",
		},
		{
			name:    "open range not last",
			rounds:  "  - range: '>3'\n    output: {content: a}\n  - output: {content: b}\n",
			wantMsg: "must be the last round",
		},
		{
			name:    "default not last",
			rounds:  "  - default: true\n    output: {content: a}\n  - output: {content: b}\n",
			wantMsg: "default round must be the last round",
		},
		{
			name:    "two defaults",
			rounds:  "  - default: true\n    output: {content: a}\n  - default: true\n    output: {content: b}\n",
			wantMsg: "at most once",
		},
		{
			name:    "default plus range",
			rounds:  "  - range: 0-2\n    default: true\n    output: {content: a}\n",
			wantMsg: "mutually exclusive",
		},
		{
			name:    "empty range",
			rounds:  "  - range: ''\n    output: {content: a}\n",
			wantMsg: "range is empty",
		},
		{
			name:    "bool range",
			rounds:  "  - range: true\n    output: {content: a}\n",
			wantMsg: "range must be a string or an integer",
		},
		{
			name:    "float range",
			rounds:  "  - range: 3.5\n    output: {content: a}\n",
			wantMsg: "invalid range",
		},
		{
			name:    "reverse span",
			rounds:  "  - range: 5-3\n    output: {content: a}\n",
			wantMsg: "end must not be smaller than start",
		},
		{
			name:    "negative range",
			rounds:  "  - range: -1\n    output: {content: a}\n",
			wantMsg: "invalid range",
		},
		{
			name:    "default not bool",
			rounds:  "  - default: yes-please\n    output: {content: a}\n",
			wantMsg: "default must be a boolean",
		},
		{
			name:    "null range",
			rounds:  "  - range:\n      -\n    output: {content: a}\n",
			wantMsg: "range must be a scalar",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := "version: 1\nid: r\nrounds:\n" + tt.rounds
			configPath := writeFixture(t, "", map[string]string{"r.yaml": script})
			_, err := Load(configPath)
			if err == nil {
				t.Fatalf("expected load error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantMsg)
			}
		})
	}
}

// TestRangeSequenceAndGapWarnings 覆盖顺位分配、空洞告警与 default 抑制告警。
func TestRangeSequenceAndGapWarnings(t *testing.T) {
	t.Run("sequential equals index", func(t *testing.T) {
		script := "version: 1\nid: s\nrounds:\n  - output: {content: a}\n  - output: {content: b}\n"
		loaded, err := Load(writeFixture(t, "", map[string]string{"s.yaml": script}))
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		rounds := loaded.Compiled["s"].Rounds
		for i := range rounds {
			if rounds[i].Start != i || rounds[i].End != i {
				t.Fatalf("rounds[%d] = [%d,%d], want [%d,%d]", i, rounds[i].Start, rounds[i].End, i, i)
			}
			if rounds[i].IsDefault {
				t.Fatalf("rounds[%d] must not be default", i)
			}
		}
		if got := loaded.Compiled["s"].DefaultRound; got != -1 {
			t.Fatalf("DefaultRound = %d, want -1", got)
		}
		if len(loaded.Warnings) != 0 {
			t.Fatalf("unexpected warnings: %v", loaded.Warnings)
		}
	})

	t.Run("gap warns without default", func(t *testing.T) {
		script := "version: 1\nid: g\nrounds:\n  - range: 0\n    output: {content: a}\n  - range: 5-7\n    output: {content: b}\n"
		loaded, err := Load(writeFixture(t, "", map[string]string{"g.yaml": script}))
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if len(loaded.Warnings) != 1 {
			t.Fatalf("expected exactly one warning, got %v", loaded.Warnings)
		}
		if !strings.Contains(loaded.Warnings[0], "1..4 is not covered") {
			t.Fatalf("warning %q does not point at the hole", loaded.Warnings[0])
		}
		if got := loaded.Compiled["g"].RangeSummary; got != "0, 5-7" {
			t.Fatalf("RangeSummary = %q, want %q", got, "0, 5-7")
		}
	})

	t.Run("default suppresses gap warning", func(t *testing.T) {
		script := "version: 1\nid: gd\nrounds:\n  - range: 0\n    output: {content: a}\n  - range: 5-7\n    output: {content: b}\n  - default: true\n    output: {content: c}\n"
		loaded, err := Load(writeFixture(t, "", map[string]string{"gd.yaml": script}))
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if len(loaded.Warnings) != 0 {
			t.Fatalf("default must suppress gap warnings, got %v", loaded.Warnings)
		}
		compiled := loaded.Compiled["gd"]
		if compiled.DefaultRound != 2 {
			t.Fatalf("DefaultRound = %d, want 2", compiled.DefaultRound)
		}
		if got := compiled.RangeSummary; got != "0, 5-7" {
			t.Fatalf("RangeSummary must exclude the default round, got %q", got)
		}
	})

	t.Run("sequence continues after explicit range", func(t *testing.T) {
		script := "version: 1\nid: sq\nrounds:\n  - range: 0-1\n    output: {content: a}\n  - output: {content: b}\n"
		loaded, err := Load(writeFixture(t, "", map[string]string{"sq.yaml": script}))
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		rounds := loaded.Compiled["sq"].Rounds
		if rounds[0].Start != 0 || rounds[0].End != 1 {
			t.Fatalf("rounds[0] = [%d,%d], want [0,1]", rounds[0].Start, rounds[0].End)
		}
		if rounds[1].Start != 2 || rounds[1].End != 2 {
			t.Fatalf("rounds[1] = [%d,%d], want [2,2]", rounds[1].Start, rounds[1].End)
		}
	})
}

// TestLocateRoundByRangeAndDefault 直接验证区间扫描与 default 兜底的判定结果。
func TestLocateRoundByRangeAndDefault(t *testing.T) {
	script := "version: 1\nid: l\nrounds:\n  - range: 0\n    output: {content: a}\n  - range: 1-3\n    output: {content: b}\n  - range: '>3'\n    output: {content: c}\n  - default: true\n    output: {content: d}\n"
	// 注意：'>3' 与 default 不能共存（都必须最后一条），这里拆成两个剧本验证。
	if _, err := Load(writeFixture(t, "", map[string]string{"l.yaml": script})); err == nil {
		t.Fatal("expected conflict between open-ended range and default")
	}

	script = "version: 1\nid: l\nrounds:\n  - range: 0\n    output: {content: a}\n  - range: 1-3\n    output: {content: b}\n  - range: 5-7\n    output: {content: c}\n  - default: true\n    output: {content: d}\n"
	loaded, err := Load(writeFixture(t, "", map[string]string{"l.yaml": script}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	compiled := loaded.Compiled["l"]

	tests := []struct {
		outputCount int
		wantIndex   int
		wantMatch   MatchKind
	}{
		{outputCount: 0, wantIndex: 1, wantMatch: MatchByRange},
		{outputCount: 2, wantIndex: 2, wantMatch: MatchByRange},
		{outputCount: 3, wantIndex: 2, wantMatch: MatchByRange},
		{outputCount: 5, wantIndex: 3, wantMatch: MatchByRange},
		{outputCount: 7, wantIndex: 3, wantMatch: MatchByRange},
		{outputCount: 4, wantIndex: 4, wantMatch: MatchByDefault},
		{outputCount: 8, wantIndex: 4, wantMatch: MatchByDefault},
		{outputCount: 99, wantIndex: 4, wantMatch: MatchByDefault},
	}
	for _, tt := range tests {
		round, matchedBy, ferr := LocateRound(compiled, tt.outputCount)
		if ferr != nil {
			t.Fatalf("output_count %d: unexpected error %v", tt.outputCount, ferr)
		}
		if round.Index != tt.wantIndex || matchedBy != tt.wantMatch {
			t.Fatalf("output_count %d: got round %d / %s, want %d / %s",
				tt.outputCount, round.Index, matchedBy, tt.wantIndex, tt.wantMatch)
		}
	}
}

// TestLocateRoundUnmatchedKeepsErrorCode 确认无 default 时错误码与标题不变，只多 ranges。
func TestLocateRoundUnmatchedKeepsErrorCode(t *testing.T) {
	script := "version: 1\nid: u\nrounds:\n  - range: 0-1\n    output: {content: a}\n"
	loaded, err := Load(writeFixture(t, "", map[string]string{"u.yaml": script}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	round, matchedBy, ferr := LocateRound(loaded.Compiled["u"], 5)
	if round != nil || matchedBy != MatchByNone {
		t.Fatalf("expected no round, got round=%v matchedBy=%s", round, matchedBy)
	}
	if ferr == nil {
		t.Fatal("expected framework error")
	}
	if ferr.Code != model.CodeRoundNotFound {
		t.Fatalf("error code = %q, want %q", ferr.Code, model.CodeRoundNotFound)
	}
	details := ferr.Details
	if details["output_count"] != 5 {
		t.Fatalf("details[output_count] = %v, want 5", details["output_count"])
	}
	if details["ranges"] != "0-1" {
		t.Fatalf("details[ranges] = %v, want 0-1", details["ranges"])
	}
}

// TestRangeEndToEnd 用真实请求验证 range/default 的应答选择与诊断字段。
func TestRangeEndToEnd(t *testing.T) {
	script := `version: 1
id: api
rounds:
  - range: 0
    output: {content: first}
  - range: 1-3
    output: {content: middle}
  - range: 5-7
    output: {content: late}
  - default: true
    output: {content: fallback}
`
	executor := newExecutor(t, "", map[string]string{"api.yaml": script})

	tests := []struct {
		outputCount int
		wantContent string
	}{
		{outputCount: 0, wantContent: "first"},
		{outputCount: 1, wantContent: "middle"},
		{outputCount: 3, wantContent: "middle"},
		{outputCount: 4, wantContent: "fallback"},
		{outputCount: 5, wantContent: "late"},
		{outputCount: 8, wantContent: "fallback"},
		{outputCount: 99, wantContent: "fallback"},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/mock/api/v1/chat/completions",
			bytes.NewBufferString(openaiBody(tt.outputCount)))
		execution, ferr := executor.Execute(rec, request, "api", "openai")
		if ferr != nil {
			t.Fatalf("output_count %d: unexpected error %v", tt.outputCount, ferr)
		}
		// Execute 只做决策，响应由调用方（controller）通过 WriteOutput 写出。
		outcome := WriteOutput(rec, request, execution.Prepared)
		execution.Finish(outcome)
		execution.Release()
		body := rec.Body.String()
		if !strings.Contains(body, tt.wantContent) {
			t.Fatalf("output_count %d: body %q does not contain %q", tt.outputCount, body, tt.wantContent)
		}
		// 诊断面：capture 记录必须能看出「第几条 round」与「怎么命中的」。
		records := executor.Capture.List()
		last := records[len(records)-1]
		if last.OutputCount == nil || *last.OutputCount != tt.outputCount {
			t.Fatalf("capture output_count = %v, want %d", last.OutputCount, tt.outputCount)
		}
		if last.RoundDef == nil {
			t.Fatal("capture round_def must be set once the round is located")
		}
		wantMatched := "range"
		if tt.wantContent == "fallback" {
			wantMatched = "default"
		}
		if last.MatchedBy != wantMatched {
			t.Fatalf("capture matched_by = %q, want %q", last.MatchedBy, wantMatched)
		}
		if last.RoundIndex == nil || *last.RoundIndex != *last.RoundDef {
			t.Fatalf("round_index %v and round_def %v must agree", last.RoundIndex, last.RoundDef)
		}
	}
}

// TestRangeEndToEndNoDefault 确认没有 default 时空洞与超界都回到 422 且错误码不变。
func TestRangeEndToEndNoDefault(t *testing.T) {
	script := `version: 1
id: bare
rounds:
  - range: 0-1
    output: {content: only}
`
	executor := newExecutor(t, "", map[string]string{"bare.yaml": script})

	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/mock/bare/v1/chat/completions",
		bytes.NewBufferString(openaiBody(5)))
	_, ferr := executor.Execute(rec, request, "bare", "openai")
	if ferr == nil {
		t.Fatal("expected round_not_found for uncovered output_count")
	}
	if ferr.Code != model.CodeRoundNotFound {
		t.Fatalf("error code = %q, want %q", ferr.Code, model.CodeRoundNotFound)
	}
	if ferr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", ferr.Status, http.StatusUnprocessableEntity)
	}
}

package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/service"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件实现 `GET /health.json` 与 `/_test/*` 管理接口的 HTTP 层。
// 业务逻辑在 service.Admin；这里只做方法校验、请求体解码与 JSON 编码。
// 管理接口不占用 max_active_requests，也不参与任何剧本的 request.count。

// adminBodyLimit 是普通管理接口（verify、批量 reset 等）的请求体上限：
// 这些接口的请求体只有 id 列表之类的短内容，64 KiB 足够。
const adminBodyLimit = 64 << 10

// signalBodyLimit 是 `POST /_test/signals/{name}.json` 的请求体上限。信号的 payload
// 是任意 JSON、且没有配置项可调（server.yaml 只有 signals.max_names），所以这里固定
// 1 MiB：足够放下一份测试数据，又不会让队列吃无界内存（最多 max_names 份）。
const signalBodyLimit = 1 << 20

// injectBodyOverhead 是 POST /_test/inject.json 请求体里 responses 之外的 JSON 外壳
// （script_id、数组括号与逗号）的余量。
const injectBodyOverhead = 4 << 10

// injectBodyLimit 给出 inject push 的请求体上限：一次 push 最多能装的就是
// max_responses_per_queue 条、每条不超过 max_response_bytes，再加上 JSON 外壳。
// 这样任何「合法且不超过容量上限」的 push 都能被完整读入，不会出现请求体先被截断、
// 用户却看到 invalid JSON 的情况；真正超限时报的是容量类错误（409）。
func injectBodyLimit(maxPerQueue int, maxResponseBytes int64) int64 {
	if maxPerQueue <= 0 || maxResponseBytes <= 0 {
		return adminBodyLimit
	}
	if int64(maxPerQueue) > (math.MaxInt64-injectBodyOverhead)/maxResponseBytes {
		return math.MaxInt64
	}
	limit := int64(maxPerQueue)*maxResponseBytes + injectBodyOverhead
	if limit < adminBodyLimit {
		return adminBodyLimit
	}
	return limit
}

// HealthPath 是就绪探测路径（F 阶段会用它做子进程就绪判断）。
const HealthPath = "/health.json"

// registerAdmin 注册全部管理接口。
func registerAdmin(mux *http.ServeMux, admin *service.Admin) {
	mux.HandleFunc(HealthPath, func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, admin.Health())
	})
	mux.HandleFunc("/_test/scripts.json", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, admin.Scripts())
	})
	mux.HandleFunc("/_test/requests", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, admin.Requests())
	})
	mux.HandleFunc("/_test/capture/snapshot.json", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, admin.Snapshot())
	})
	mux.HandleFunc("/_test/capture/verify.json", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		var body verifyRequest
		if ferr := decodeAdminBody(w, r, &body); ferr != nil {
			writeError(w, ferr)
			return
		}
		report, ferr := admin.Verify(body.InstanceID, body.Cursor, body.ScriptIDs, body.AllowFrameworkErrors)
		if ferr != nil {
			writeError(w, ferr)
			return
		}
		writeJSON(w, http.StatusOK, report)
	})
	mux.HandleFunc("/_test/capture/clear.json", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		writeJSON(w, http.StatusOK, admin.Clear())
	})
	mux.HandleFunc("/_test/counters/reset.json", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		var body resetManyRequest
		if ferr := decodeAdminBody(w, r, &body); ferr != nil {
			writeError(w, ferr)
			return
		}
		result, ferr := admin.ResetCounters(body.ScriptIDs)
		if ferr != nil {
			writeError(w, ferr)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("/_test/scripts/", handleScriptCounter(admin))
	mux.HandleFunc("/_test/inject.json", handleInject(admin))
	mux.HandleFunc("/_test/signals.json", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, admin.SignalPending())
	})
	mux.HandleFunc("/_test/signals/", handleSignal(admin))
	mux.HandleFunc("/_test/runtime/reset.json", func(w http.ResponseWriter, r *http.Request) {
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		writeJSON(w, http.StatusOK, admin.RuntimeReset())
	})
}

// injectRequest 是 `POST /_test/inject.json` 的请求体：script_id 与 responses
// （每条响应的形状与剧本的 output 相同，原文交给 service 编译校验）。
type injectRequest struct {
	ScriptID  string            `json:"script_id"`
	Responses []json.RawMessage `json:"responses"`
}

// handleInject 处理 `/_test/inject.json` 的 GET / POST / DELETE。
func handleInject(admin *service.Admin) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, admin.InjectQueues())
		case http.MethodPost:
			var body injectRequest
			_, maxPerQueue, maxResponseBytes := admin.Inject.Limits()
			limit := injectBodyLimit(maxPerQueue, maxResponseBytes)
			overflow := func(size int64) *model.FrameworkError {
				ferr := model.NewFrameworkError(model.CodeInjectLimitExceeded,
					fmt.Sprintf("inject request body exceeds %d bytes (max_responses_per_queue × max_response_bytes); push fewer or smaller responses",
						limit))
				ferr.WithDetails("max_responses_per_queue", maxPerQueue)
				ferr.WithDetails("max_response_bytes", maxResponseBytes)
				return ferr
			}
			if ferr := decodeAdminBodyUpTo(r, &body, limit, overflow); ferr != nil {
				writeError(w, ferr)
				return
			}
			result, ferr := admin.InjectPush(body.ScriptID, body.Responses)
			if ferr != nil {
				writeError(w, ferr)
				return
			}
			writeJSON(w, http.StatusOK, result)
		case http.MethodDelete:
			scriptID := r.URL.Query().Get("script_id")
			result, ferr := admin.InjectClear(scriptID)
			if ferr != nil {
				writeError(w, ferr)
				return
			}
			writeJSON(w, http.StatusOK, result)
		default:
			methodNotAllowed(w, r, "GET, POST, DELETE")
		}
	}
}

// signalRequest 是 `POST /_test/signals/{name}.json` 的请求体；省略 payload 表示 null。
type signalRequest struct {
	Payload json.RawMessage `json:"payload"`
}

// handleSignal 处理 `/_test/signals/{name}.json` 的 POST（raise）与 DELETE（clear）。
func handleSignal(admin *service.Admin) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/_test/signals/")
		if !strings.HasSuffix(rest, ".json") {
			writeError(w, unknownAdminPath(r.URL.Path))
			return
		}
		name := strings.TrimSuffix(rest, ".json")
		if name == "" || strings.Contains(name, "/") {
			writeError(w, unknownAdminPath(r.URL.Path))
			return
		}
		switch r.Method {
		case http.MethodPost:
			var body signalRequest
			overflow := func(size int64) *model.FrameworkError {
				ferr := model.NewFrameworkError(model.CodeSignalLimitExceeded,
					fmt.Sprintf("signal body exceeds %d bytes", signalBodyLimit))
				ferr.WithDetails("signal", name)
				ferr.WithDetails("max_body_bytes", signalBodyLimit)
				return ferr
			}
			if ferr := decodeAdminBodyUpTo(r, &body, signalBodyLimit, overflow); ferr != nil {
				writeError(w, ferr)
				return
			}
			payload, err := decodeSignalPayload(body.Payload)
			if err != nil {
				writeError(w, model.NewFrameworkError(model.CodeInvalidJSON,
					"invalid signal payload: "+err.Error()))
				return
			}
			result, ferr := admin.RaiseSignal(name, payload)
			if ferr != nil {
				writeError(w, ferr)
				return
			}
			writeJSON(w, http.StatusOK, result)
		case http.MethodDelete:
			result, ferr := admin.ClearSignal(name)
			if ferr != nil {
				writeError(w, ferr)
				return
			}
			writeJSON(w, http.StatusOK, result)
		default:
			methodNotAllowed(w, r, "POST, DELETE")
		}
	}
}

// decodeSignalPayload 解码信号 payload：数字保留原始十进制文本（utils.Number），
// 空 payload 视为 null。
func decodeSignalPayload(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return utils.NormalizeJSON(value), nil
}

// methodNotAllowed 写 405 并在 Allow 里列出全部支持的方法。
func methodNotAllowed(w http.ResponseWriter, r *http.Request, methods string) {
	w.Header().Set("Allow", methods)
	writeError(w, model.NewFrameworkError(model.CodeMethodNotAllowed,
		"method "+r.Method+" is not allowed; this endpoint accepts "+methods))
}

// verifyRequest 是 `POST /_test/capture/verify.json` 的请求体。
type verifyRequest struct {
	InstanceID           string   `json:"instance_id"`
	Cursor               uint64   `json:"cursor"`
	ScriptIDs            []string `json:"script_ids"`
	AllowFrameworkErrors bool     `json:"allow_framework_errors"`
}

// resetManyRequest 是 `POST /_test/counters/reset.json` 的请求体；省略 script_ids 表示全部剧本。
type resetManyRequest struct {
	ScriptIDs []string `json:"script_ids"`
}

// handleScriptCounter 处理 `/_test/scripts/{id}/counter.json` 与
// `/_test/scripts/{id}/counter/reset.json` 两条带剧本 id 的路径。
func handleScriptCounter(admin *service.Admin) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/_test/scripts/")
		switch {
		case strings.HasSuffix(rest, "/counter/reset.json"):
			id := strings.TrimSuffix(rest, "/counter/reset.json")
			if id == "" || strings.Contains(id, "/") {
				writeError(w, unknownAdminPath(r.URL.Path))
				return
			}
			if !allowMethod(w, r, http.MethodPost) {
				return
			}
			view, ferr := admin.ResetCounter(id)
			if ferr != nil {
				writeError(w, ferr)
				return
			}
			writeJSON(w, http.StatusOK, view)
		case strings.HasSuffix(rest, "/counter.json"):
			id := strings.TrimSuffix(rest, "/counter.json")
			if id == "" || strings.Contains(id, "/") {
				writeError(w, unknownAdminPath(r.URL.Path))
				return
			}
			if !allowMethod(w, r, http.MethodGet) {
				return
			}
			view, ferr := admin.Counter(id)
			if ferr != nil {
				writeError(w, ferr)
				return
			}
			writeJSON(w, http.StatusOK, view)
		default:
			writeError(w, unknownAdminPath(r.URL.Path))
		}
	}
}

// allowMethod 校验方法；不允许时写 405 并返回 false。
func allowMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, model.NewFrameworkError(model.CodeMethodNotAllowed,
		"method "+r.Method+" is not allowed; this endpoint accepts "+method))
	return false
}

// decodeAdminBody 严格解码管理接口的 JSON 请求体；空 body 视为全默认值。
func decodeAdminBody(w http.ResponseWriter, r *http.Request, target any) *model.FrameworkError {
	return decodeAdminBodyUpTo(r, target, adminBodyLimit, nil)
}

// decodeAdminBodyUpTo 在上限以内严格解码请求体。超过上限时用 overflow 构造错误
// （传 nil 则报 invalid_json）；请求体先整块读进来再解码，避免流式解码在截断处
// 抛出「unexpected EOF」这类误导性报错。空 body 视为全默认值。
func decodeAdminBodyUpTo(r *http.Request, target any, limit int64, overflow func(int64) *model.FrameworkError) *model.FrameworkError {
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return model.NewFrameworkError(model.CodeInvalidJSON, "invalid admin request body: "+err.Error())
	}
	if int64(len(raw)) > limit {
		if overflow != nil {
			return overflow(limit)
		}
		return model.NewFrameworkError(model.CodeInvalidJSON,
			fmt.Sprintf("invalid admin request body: exceeds %d bytes", limit))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return model.NewFrameworkError(model.CodeInvalidJSON, "invalid admin request body: "+err.Error())
	}
	return nil
}

// unknownAdminPath 构造管理接口的未知路径错误。
func unknownAdminPath(path string) *model.FrameworkError {
	return model.NewFrameworkError(model.CodeScriptNotFound, "no admin route matches "+path)
}

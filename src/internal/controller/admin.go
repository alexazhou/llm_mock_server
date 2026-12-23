package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/service"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件实现 `GET /health.json` 与 `/_test/*` 管理接口的 HTTP 层。
// 业务逻辑在 service.Admin；这里只做方法校验、请求体解码与 JSON 编码。
// 管理接口不占用 max_active_requests，也不参与任何剧本的 request.count。

// adminBodyLimit 是管理接口请求体上限：只有 verify 与批量 reset 需要请求体。
const adminBodyLimit = 64 << 10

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
			if ferr := decodeAdminBody(w, r, &body); ferr != nil {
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
			if ferr := decodeAdminBody(w, r, &body); ferr != nil {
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
	decoder := json.NewDecoder(io.LimitReader(r.Body, adminBodyLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		ferr := model.NewFrameworkError(model.CodeInvalidJSON, "invalid admin request body: "+err.Error())
		return ferr
	}
	return nil
}

// unknownAdminPath 构造管理接口的未知路径错误。
func unknownAdminPath(path string) *model.FrameworkError {
	return model.NewFrameworkError(model.CodeScriptNotFound, "no admin route matches "+path)
}

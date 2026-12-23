package model

import "net/http"

// 框架错误码（配置参考 §9）。B 阶段只产生其中的请求输入/选择类错误。
const (
	CodeInvalidJSON            = "mock_invalid_json"
	CodeScriptNotFound         = "mock_script_not_found"
	CodeMethodNotAllowed       = "mock_method_not_allowed"
	CodeBodyReadTimeout        = "mock_body_read_timeout"
	CodeBodyTooLarge           = "mock_body_too_large"
	CodeProtocolInvalid        = "mock_protocol_invalid"
	CodeOutputCountUnavailable = "mock_output_count_unavailable"
	CodeRoundNotFound          = "mock_round_not_found"
	CodeAssertionFailed        = "mock_assertion_failed"
	CodeOutputNotFound         = "mock_output_not_found"
	CodeOutputConditionError   = "mock_output_condition_error"
	CodeCapacityExceeded       = "mock_capacity_exceeded"
	CodeOutputPrepareError     = "mock_output_prepare_error"
	CodeInternalError          = "mock_internal_error"

	// D 阶段（capture 与管理接口）新增。技术设计 §8 只规定了行为，没有给出
	// 这几个错误的码名与状态码取值，取值见交付报告的「文档空白」一节。
	CodeCaptureWindowLost       = "mock_capture_window_lost"
	CodeCaptureInstanceMismatch = "mock_capture_instance_mismatch"
	CodeCaptureRecordTooLarge   = "mock_capture_record_too_large"
	CodeCounterResetConflict    = "mock_counter_reset_conflict"
	CodeCounterUnknownScript    = "mock_counter_unknown_script"

	// 事件注入（inject）与信号等待（signal）新增。设计稿只规定了「4xx 拒绝」与
	// 「on_timeout: error 是协议错误」，没有给出码名与状态码，取值见交付报告的
	// 「文档空白」一节。
	CodeInjectInvalid       = "mock_inject_invalid"
	CodeInjectLimitExceeded = "mock_inject_limit_exceeded"
	CodeSignalInvalid       = "mock_signal_invalid"
	CodeSignalLimitExceeded = "mock_signal_limit_exceeded"
	CodeWaitTimeout         = "mock_wait_timeout"
)

// FrameworkError 是响应头提交之前统一返回的结构化错误。
type FrameworkError struct {
	Status  int
	Code    string
	Message string
	// Details 使用稳定 JSON 字段名，按场景填充；不含 Go 类型名或调用栈。
	Details map[string]any
}

func (e *FrameworkError) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// NewFrameworkError 构造一个带默认 HTTP 状态映射的框架错误。
func NewFrameworkError(code, message string) *FrameworkError {
	return &FrameworkError{Status: StatusForCode(code), Code: code, Message: message}
}

// WithDetails 追加诊断字段，返回自身便于链式构造。
func (e *FrameworkError) WithDetails(key string, value any) *FrameworkError {
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	e.Details[key] = value
	return e
}

// StatusForCode 返回错误码到 HTTP 状态码的固定映射。
func StatusForCode(code string) int {
	switch code {
	case CodeInvalidJSON:
		return http.StatusBadRequest
	case CodeScriptNotFound:
		return http.StatusNotFound
	case CodeMethodNotAllowed:
		return http.StatusMethodNotAllowed
	case CodeBodyReadTimeout:
		return http.StatusRequestTimeout
	case CodeBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeProtocolInvalid, CodeOutputCountUnavailable, CodeRoundNotFound, CodeAssertionFailed:
		return http.StatusUnprocessableEntity
	case CodeCapacityExceeded:
		return http.StatusServiceUnavailable
	case CodeOutputNotFound, CodeOutputConditionError, CodeOutputPrepareError, CodeInternalError:
		return http.StatusInternalServerError
	case CodeCaptureInstanceMismatch, CodeCounterUnknownScript:
		return http.StatusBadRequest
	case CodeInjectInvalid, CodeSignalInvalid:
		return http.StatusBadRequest
	case CodeInjectLimitExceeded, CodeSignalLimitExceeded:
		// 容量类拒绝：与容量超限同一口径（不静默丢弃，调用方需自己收敛）。
		return http.StatusConflict
	case CodeWaitTimeout:
		// on_timeout: error —— 等到超时仍未收到信号，按协议错误返回。
		return http.StatusGatewayTimeout
	case CodeCaptureWindowLost, CodeCounterResetConflict:
		// fail closed：窗口不完整或有活动请求时不能让调用方把结果当成完整通过。
		return http.StatusConflict
	case CodeCaptureRecordTooLarge:
		return http.StatusInternalServerError
	}
	return http.StatusInternalServerError
}

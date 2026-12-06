package model

import (
	"net/http"
	"net/url"
)

// RequestContext 是单次请求的只读视图，供系统 key、断言与条件求值读取。
// 除 Count 之外的字段在协议解析后即固定，Count 在输入断言全部通过后才写入。
type RequestContext struct {
	RequestID string
	Protocol  string
	// ScriptID 是命中的剧本 id（注册表 key）。
	ScriptID string
	Method   string
	Path     string

	// BodyText 是通过严格 UTF-8 校验后的原始请求 body 文本。
	BodyText string
	// JSONBody 是解析后的请求 JSON（数字保留原始十进制文本）。
	JSONBody any
	// Header 与 Query 保留完整请求信息。
	Header http.Header
	Query  url.Values

	// Parsed 表示协议解析已成功；为 false 时 OutputCount 无意义，不进诊断。
	Parsed bool
	// Model / Stream 来自协议解析器。
	Model  string
	Stream bool
	// OutputCount 是请求历史中已包含的模型输出轮数。
	OutputCount int
	// RoundInput 是最后一个历史模型输出之后新增的输入项列表。
	RoundInput any
	// RoundIndex 是定位到的 round 序号（1 起）；0 表示尚未定位。
	// 它是「第几条 round 配置」，与 OutputCount 没有固定换算关系。
	RoundIndex int
	// RoundDef 与 RoundIndex 同值，是诊断里对外承诺的字段名。
	RoundDef int
	// MatchedBy 说明 round 是被显式区间命中（range）还是由 default 兜底（default）。
	MatchedBy string
	// Count 是 request.count；nil 表示尚未分配。
	Count *uint64
	// Vars 是本轮 input.capture 捕获到的变量：正则捕获是 string，直取保留原值类型。
	// 每请求独立、不跨请求复用；output 里的 {var: …} 从这里取值。
	Vars map[string]any
}

package service

import (
	"fmt"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件是进程级「事件注入」队列：管理接口按 script_id push 一组 output 形状的
// 响应（content / reasoning / tool_calls / error / config / steps），之后该剧本的
// 请求先消费队列（FIFO），队列空则原样走剧本的 round 定位。
//
// 设计取舍（见交付报告「语义决定」）：
//   - 注入只按 script_id 分队列，不带 run id：同一脚本的并发用例须自行独占 script_id；
//   - 响应在 push 时就编译并静态校验（与剧本 output 同一套管线），不合法当场 400；
//   - 一条请求只消费一条注入响应；命中注入后不再跑 assert / capture / round 定位；
//   - 状态是进程级的，只有 DELETE 与 /_test/runtime/reset.json 能清，不做 TTL。
type InjectStore struct {
	mu               sync.Mutex
	maxQueues        int
	maxPerQueue      int
	maxResponseBytes int64
	queues           map[string]*injectQueue
	// nextIndex 记录每个脚本已分配到的注入序号下界：进程内单调递增，队列清空或
	// reset 都不回退，便于区分「同一批」与「清了再来」。
	nextIndex map[string]int
}

// injectQueue 是单个脚本的待消费队列（items 按 FIFO 排列）。
type injectQueue struct {
	items []*InjectedResponse
}

// InjectedResponse 是一条已编译的注入响应。
type InjectedResponse struct {
	ScriptID string
	// Index 是该响应在该脚本注入流里的 0 基序号，用于 capture 的 injected.index。
	Index  int
	Output *CompiledOutput
	// Bytes 是 push 时这条响应的 JSON 字节数（受 inject.max_response_bytes 约束）。
	Bytes int
}

// NewInjectStore 创建注入队列集合。
func NewInjectStore(maxQueues, maxPerQueue, maxBytes int64) *InjectStore {
	return &InjectStore{
		maxQueues:        int(maxQueues),
		maxPerQueue:      int(maxPerQueue),
		maxResponseBytes: maxBytes,
		queues:           make(map[string]*injectQueue),
		nextIndex:        make(map[string]int),
	}
}

// Limits 返回三个容量上限（用于错误诊断）。
func (s *InjectStore) Limits() (maxQueues, maxPerQueue int, maxResponseBytes int64) {
	return s.maxQueues, s.maxPerQueue, s.maxResponseBytes
}

// Push 把一组已编译的注入响应追加到该脚本的队列尾部（FIFO 顺序与 responses 一致）。
// 容量校验全部在做任何修改之前完成：超限则一条都不落库。
func (s *InjectStore) Push(scriptID string, items []*InjectedResponse) *model.FrameworkError {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(items) == 0 {
		return model.NewFrameworkError(model.CodeInjectInvalid, "responses must contain at least one output")
	}
	for i, item := range items {
		if int64(item.Bytes) > s.maxResponseBytes {
			ferr := model.NewFrameworkError(model.CodeInjectLimitExceeded,
				fmt.Sprintf("injected response exceeds max_response_bytes (%d > %d)", item.Bytes, s.maxResponseBytes))
			ferr.WithDetails("script_id", scriptID)
			ferr.WithDetails("index", i)
			ferr.WithDetails("max_response_bytes", s.maxResponseBytes)
			return ferr
		}
	}
	queue, exists := s.queues[scriptID]
	if !exists && len(s.queues) >= s.maxQueues {
		ferr := model.NewFrameworkError(model.CodeInjectLimitExceeded,
			fmt.Sprintf("too many inject queues: max_queues is %d", s.maxQueues))
		ferr.WithDetails("script_id", scriptID)
		ferr.WithDetails("max_queues", s.maxQueues)
		return ferr
	}
	pending := 0
	if exists {
		pending = len(queue.items)
	}
	if pending+len(items) > s.maxPerQueue {
		ferr := model.NewFrameworkError(model.CodeInjectLimitExceeded,
			fmt.Sprintf("inject queue for script %q would hold %d responses; max_responses_per_queue is %d",
				scriptID, pending+len(items), s.maxPerQueue))
		ferr.WithDetails("script_id", scriptID)
		ferr.WithDetails("pending", pending)
		ferr.WithDetails("pushing", len(items))
		ferr.WithDetails("max_responses_per_queue", s.maxPerQueue)
		return ferr
	}
	if !exists {
		queue = &injectQueue{}
		s.queues[scriptID] = queue
	}
	next := s.nextIndex[scriptID]
	for _, item := range items {
		item.ScriptID = scriptID
		item.Index = next
		next++
		queue.items = append(queue.items, item)
	}
	s.nextIndex[scriptID] = next
	return nil
}

// Pop 取出该脚本队头的注入响应；队列空则移除该队列并返回 ok=false（回落 round）。
func (s *InjectStore) Pop(scriptID string) (*InjectedResponse, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, ok := s.queues[scriptID]
	if !ok || len(queue.items) == 0 {
		return nil, false
	}
	item := queue.items[0]
	if len(queue.items) == 1 {
		delete(s.queues, scriptID)
	} else {
		queue.items = queue.items[1:]
	}
	return item, true
}

// Pending 返回每个脚本的待消费注入条数（空队列已被 Pop 移除，因此不会出现 0）。
func (s *InjectStore) Pending() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.queues))
	for scriptID, queue := range s.queues {
		out[scriptID] = len(queue.items)
	}
	return out
}

// Clear 清掉某个脚本的全部待消费注入响应，返回清掉的条数。
// 该脚本的注入序号不重置：injected.index 在进程内单调，便于区分「同一批」与「清了再来」。
func (s *InjectStore) Clear(scriptID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, ok := s.queues[scriptID]
	if !ok {
		return 0
	}
	cleared := len(queue.items)
	delete(s.queues, scriptID)
	return cleared
}

// Reset 清掉全部脚本的注入队列，返回被清掉的脚本数与响应条数。
func (s *InjectStore) Reset() (scripts int, responses int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, queue := range s.queues {
		scripts++
		responses += len(queue.items)
	}
	s.queues = make(map[string]*injectQueue)
	return scripts, responses
}

// CompileInjectedResponse 把一条注入响应（JSON，形状与剧本的 output 相同）编译成
// 与剧本 output 同构的 CompiledOutput。编译复用剧本 output 的同一套管线
// （有效配置解析 → steps 编译 → 值编译 → 静态字节上限），因此任何不合法都会在这里被拒。
func CompileInjectedResponse(loaded *Loaded, scriptID string, index int, raw []byte) (*CompiledOutput, *model.FrameworkError) {
	compiled, ok := loaded.Compiled[scriptID]
	if !ok {
		ferr := model.NewFrameworkError(model.CodeInjectInvalid,
			fmt.Sprintf("script %q is not registered", scriptID))
		ferr.WithDetails("script_id", scriptID)
		return nil, ferr
	}
	file := fmt.Sprintf("inject:%s", scriptID)
	path := fmt.Sprintf("responses[%d]", index)
	fail := func(err error) (*CompiledOutput, *model.FrameworkError) {
		ferr := model.NewFrameworkError(model.CodeInjectInvalid, path+": "+err.Error())
		ferr.WithDetails("script_id", scriptID)
		ferr.WithDetails("index", index)
		return nil, ferr
	}
	doc, err := utils.DecodeSingleDocument(raw, file)
	if err != nil {
		return fail(err)
	}
	if doc == nil || len(doc.Content) == 0 {
		return fail(fmt.Errorf("must be an object with the same fields as a script output"))
	}
	root := utils.Root(doc)
	if root.Kind != yaml.MappingNode {
		return fail(fmt.Errorf("must be an object with the same fields as a script output"))
	}
	var out model.RoundOutput
	if err := utils.DecodeStrictInto(raw, file, doc, &out); err != nil {
		return fail(err)
	}
	if len(out.When) > 0 {
		return fail(fmt.Errorf("when is not allowed in an injected response; injection has no candidate selection"))
	}
	// 与剧本一致：除 arguments / default / usage 数字之外不接受显式 null。
	if err := NewNullRejecter(&model.Script{Rounds: []model.Round{{Output: &out}}}).Check(file, doc, ""); err != nil {
		return fail(err)
	}
	if err := validateOutputAt(file, root, path, &out); err != nil {
		return fail(err)
	}
	candidate := &CompiledOutput{Index: 0, Fallback: true, Output: &out}
	if err := compileOneOutput(candidate, compiled, root, path, filepathDir(compiled.Entry.AbsPath), loaded.Resolved); err != nil {
		return fail(err)
	}
	// 注入响应没有 round 与 capture，能声明的变量只有它自己 wait.payload 声明的那些。
	payloads, err := validateSignalWaits(path, candidate.Steps, nil)
	if err != nil {
		return fail(err)
	}
	if err := CheckVarRefs(file, root, path, nil, payloads...); err != nil {
		return fail(err)
	}
	return candidate, nil
}

package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/alexazhou/llm_mock_server/internal/constants"
	"github.com/alexazhou/llm_mock_server/internal/model"
)

// 本文件是进程级「测试信号」总线：管理接口 raise 一个命名信号，剧本里的
// wait.signal 消费它。语义选择与理由：
//
//   - 每个信号名一条 FIFO 待消费列表，元素就是 raise 时给的 payload（可为 null）；
//   - 允许「先 raise 后 wait」（payload 入队等消费），也允许等待者先到；
//   - 无 timeout 的等待一直阻塞到信号到达或请求上下文结束（客户端取消/服务关闭）；
//   - 状态是进程级的，只有 DELETE 与 /_test/runtime/reset.json 能清，不做 TTL。
type SignalStore struct {
	mu       sync.Mutex
	maxNames int
	// queues 是每个信号名的待消费 payload 列表（FIFO）。
	queues map[string][]any
	// waiters 是已在等待、尚未收到信号的一方（FIFO），raise 直接投递给队头。
	waiters map[string][]chan any
}

// NewSignalStore 创建信号总线；maxNames 是同时存在的信号名上限。
func NewSignalStore(maxNames int64) *SignalStore {
	if maxNames <= 0 {
		maxNames = constants.DefaultSignalsMaxNames
	}
	return &SignalStore{
		maxNames: int(maxNames),
		queues:   make(map[string][]any),
		waiters:  make(map[string][]chan any),
	}
}

// MaxNames 返回信号名上限。
func (s *SignalStore) MaxNames() int { return s.maxNames }

// Raise 投递一个信号：有等待者直接交给队头，否则入队。返回该名字的待消费数量。
// 信号名非法或新名字超过 max_names 时返回 4xx 框架错误（不静默丢弃）。
func (s *SignalStore) Raise(name string, payload any) (int, *model.FrameworkError) {
	if err := checkSignalName(name); err != nil {
		ferr := model.NewFrameworkError(model.CodeSignalInvalid, err.Error())
		ferr.WithDetails("signal", name)
		return 0, ferr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if waiters := s.waiters[name]; len(waiters) > 0 {
		waiters[0] <- payload
		if len(waiters) == 1 {
			delete(s.waiters, name)
		} else {
			s.waiters[name] = waiters[1:]
		}
		return 0, nil
	}
	if _, exists := s.queues[name]; !exists && len(s.queues) >= s.maxNames {
		ferr := model.NewFrameworkError(model.CodeSignalLimitExceeded,
			fmt.Sprintf("too many pending signal names: max_names is %d", s.maxNames))
		ferr.WithDetails("signal", name)
		ferr.WithDetails("max_names", s.maxNames)
		return 0, ferr
	}
	s.queues[name] = append(s.queues[name], payload)
	return len(s.queues[name]), nil
}

// Await 阻塞等待一个信号。返回值：
//   - ok=false：ctx 结束（客户端取消或服务关闭），timedOut 无意义；
//   - timedOut=true：hasTimeout 且等到超时；
//   - 否则 payload 是消费到的信号值（可能为 nil）。
func (s *SignalStore) Await(ctx context.Context, name string, timeout time.Duration, hasTimeout bool) (payload any, timedOut bool, waited time.Duration, ok bool) {
	start := time.Now()
	waitCtx := ctx
	if hasTimeout {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	value, got := s.consume(waitCtx, name)
	waited = time.Since(start)
	if got {
		return value, false, waited, true
	}
	if ctx.Err() != nil {
		return nil, false, waited, false
	}
	return nil, true, waited, true
}

// consume 先看队头（先 raise 后 wait），没有就注册等待者。
// 返回 ok=false 表示 ctx 结束且没有拿到信号；取消时摘除自己注册的等待者，避免泄漏。
func (s *SignalStore) consume(ctx context.Context, name string) (any, bool) {
	s.mu.Lock()
	if queue := s.queues[name]; len(queue) > 0 {
		payload := queue[0]
		if len(queue) == 1 {
			delete(s.queues, name)
		} else {
			s.queues[name] = queue[1:]
		}
		s.mu.Unlock()
		return payload, true
	}
	waiter := make(chan any, 1)
	s.waiters[name] = append(s.waiters[name], waiter)
	s.mu.Unlock()

	select {
	case payload := <-waiter:
		return payload, true
	case <-ctx.Done():
		s.removeWaiter(name, waiter)
		// 取消与 raise 同时发生时 raise 可能刚刚投递：以拿到值为准，避免丢信号。
		select {
		case payload := <-waiter:
			return payload, true
		default:
		}
		return nil, false
	}
}

// removeWaiter 把某个等待者从队列里摘掉。
func (s *SignalStore) removeWaiter(name string, waiter chan any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiters := s.waiters[name]
	for i, item := range waiters {
		if item == waiter {
			waiters = append(waiters[:i], waiters[i+1:]...)
			break
		}
	}
	if len(waiters) == 0 {
		delete(s.waiters, name)
		return
	}
	s.waiters[name] = waiters
}

// PendingSignals 返回每个信号名的待消费数量：有排队 payload 的名字给出实际数量，
// 只有等待者（pending 0）的名字也会列出，便于排查「谁在等」。
func (s *SignalStore) PendingSignals() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.queues)+len(s.waiters))
	for name := range s.waiters {
		out[name] = 0
	}
	for name, queue := range s.queues {
		out[name] = len(queue)
	}
	return out
}

// ClearSignal 丢弃某个信号名的全部待消费 payload，返回清掉的数量。
func (s *SignalStore) ClearSignal(name string) (int, *model.FrameworkError) {
	if err := checkSignalName(name); err != nil {
		ferr := model.NewFrameworkError(model.CodeSignalInvalid, err.Error())
		ferr.WithDetails("signal", name)
		return 0, ferr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cleared := len(s.queues[name])
	delete(s.queues, name)
	return cleared, nil
}

// ResetSignals 丢弃全部待消费信号，返回被清掉的信号名数量与 payload 总数。
// 已在等待的一方不受影响：它们属于在途请求，由请求上下文决定何时退出。
func (s *SignalStore) ResetSignals() (names int, payloads int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, queue := range s.queues {
		names++
		payloads += len(queue)
	}
	s.queues = make(map[string][]any)
	return names, payloads
}

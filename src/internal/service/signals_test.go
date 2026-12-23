package service

import (
	"context"
	"testing"
	"time"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// TestSignalStoreFIFO 锁定信号队列的 FIFO 语义：先 raise 的 payload 先被消费。
func TestSignalStoreFIFO(t *testing.T) {
	store := NewSignalStore(4)
	for _, payload := range []any{"first", "second", "third"} {
		if _, ferr := store.Raise("gate", payload); ferr != nil {
			t.Fatalf("raise: %v", ferr)
		}
	}
	if got := store.PendingSignals()["gate"]; got != 3 {
		t.Fatalf("pending = %d, want 3", got)
	}
	for _, want := range []string{"first", "second", "third"} {
		payload, timedOut, _, ok := store.Await(context.Background(), "gate", 0, false)
		if !ok || timedOut {
			t.Fatalf("await: ok=%v timedOut=%v", ok, timedOut)
		}
		if payload != want {
			t.Fatalf("payload = %v, want %v", payload, want)
		}
	}
	if pending := store.PendingSignals(); len(pending) != 0 {
		t.Fatalf("queue must be removed when empty, got %#v", pending)
	}
}

// TestSignalStorePayloadTypePreserved 确认 payload 的类型与数字原文原样保留。
func TestSignalStorePayloadTypePreserved(t *testing.T) {
	store := NewSignalStore(4)
	payload := map[string]any{"job_id": utils.Number("7"), "ok": true, "nested": map[string]any{"n": utils.Number("1.50")}}
	if _, ferr := store.Raise("gate", payload); ferr != nil {
		t.Fatalf("raise: %v", ferr)
	}
	got, _, _, ok := store.Await(context.Background(), "gate", 0, false)
	if !ok {
		t.Fatal("await must consume the queued payload")
	}
	object, isObject := got.(map[string]any)
	if !isObject {
		t.Fatalf("payload = %#v, want object", got)
	}
	if object["job_id"] != utils.Number("7") {
		t.Fatalf("job_id = %#v, want utils.Number(7)", object["job_id"])
	}
	if raw, err := utils.CompactJSON(object); err != nil || string(raw) != `{"job_id":7,"nested":{"n":1.50},"ok":true}` {
		t.Fatalf("compact = %s (err=%v)", raw, err)
	}
}

// TestSignalStoreNullPayload：raise 省略 payload 等价于 null，队列里仍然占一个位置。
func TestSignalStoreNullPayload(t *testing.T) {
	store := NewSignalStore(4)
	if pending, ferr := store.Raise("gate", nil); ferr != nil || pending != 1 {
		t.Fatalf("raise nil payload: pending=%d ferr=%v", pending, ferr)
	}
	payload, _, _, ok := store.Await(context.Background(), "gate", 0, false)
	if !ok || payload != nil {
		t.Fatalf("await: ok=%v payload=%#v", ok, payload)
	}
}

// TestSignalStoreWaitBeforeRaise：等待者先到，raise 直接投递给它（pending 归 0）。
func TestSignalStoreWaitBeforeRaise(t *testing.T) {
	store := NewSignalStore(4)
	type result struct {
		payload any
		ok      bool
	}
	done := make(chan result, 1)
	go func() {
		payload, _, _, ok := store.Await(context.Background(), "gate", 0, false)
		done <- result{payload: payload, ok: ok}
	}()
	waitFor(t, func() bool { return len(store.PendingSignals()) == 1 && store.PendingSignals()["gate"] == 0 })
	pending, ferr := store.Raise("gate", "hello")
	if ferr != nil {
		t.Fatalf("raise: %v", ferr)
	}
	if pending != 0 {
		t.Fatalf("pending = %d, want 0 (delivered to the waiting request)", pending)
	}
	select {
	case got := <-done:
		if !got.ok || got.payload != "hello" {
			t.Fatalf("await result = %#v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting request was not woken up by raise")
	}
}

// TestSignalStoreMaxNames 锁定 signals.max_names：新名字超限拒绝，已有名字仍可继续 raise。
func TestSignalStoreMaxNames(t *testing.T) {
	store := NewSignalStore(2)
	if _, ferr := store.Raise("a", 1); ferr != nil {
		t.Fatalf("raise a: %v", ferr)
	}
	if _, ferr := store.Raise("b", 1); ferr != nil {
		t.Fatalf("raise b: %v", ferr)
	}
	_, ferr := store.Raise("c", 1)
	if ferr == nil || ferr.Code != model.CodeSignalLimitExceeded {
		t.Fatalf("expected mock_signal_limit_exceeded, got %v", ferr)
	}
	if ferr.Status != 409 {
		t.Fatalf("status = %d, want 409", ferr.Status)
	}
	if _, ferr := store.Raise("a", 2); ferr != nil {
		t.Fatalf("existing name must still be raisable: %v", ferr)
	}
}

// TestSignalStoreInvalidName：名字不符合 ^[A-Za-z_][A-Za-z0-9_.-]{0,63}$ 时 400。
func TestSignalStoreInvalidName(t *testing.T) {
	store := NewSignalStore(4)
	for _, name := range []string{"1gate", "gate/one", "", "ga te"} {
		_, ferr := store.Raise(name, 1)
		if ferr == nil || ferr.Code != model.CodeSignalInvalid {
			t.Fatalf("name %q: expected mock_signal_invalid, got %v", name, ferr)
		}
		if ferr.Status != 400 {
			t.Fatalf("name %q: status = %d, want 400", name, ferr.Status)
		}
	}
}

// TestSignalStoreClearAndReset：DELETE 与 runtime/reset 的清理口径。
func TestSignalStoreClearAndReset(t *testing.T) {
	store := NewSignalStore(4)
	for i := 0; i < 2; i++ {
		if _, ferr := store.Raise("a", i); ferr != nil {
			t.Fatalf("raise a: %v", ferr)
		}
	}
	if _, ferr := store.Raise("b", "x"); ferr != nil {
		t.Fatalf("raise b: %v", ferr)
	}
	cleared, ferr := store.ClearSignal("a")
	if ferr != nil || cleared != 2 {
		t.Fatalf("clear a: cleared=%d ferr=%v", cleared, ferr)
	}
	if _, exists := store.PendingSignals()["a"]; exists {
		t.Fatal("signal a must be gone after clear")
	}
	names, payloads := store.ResetSignals()
	if names != 1 || payloads != 1 {
		t.Fatalf("reset = names %d payloads %d, want 1/1", names, payloads)
	}
	if pending := store.PendingSignals(); len(pending) != 0 {
		t.Fatalf("pending after reset = %#v", pending)
	}
}

// TestSignalStoreAwaitCancel：请求上下文结束时等待立即返回 ok=false，且不残留等待者。
func TestSignalStoreAwaitCancel(t *testing.T) {
	store := NewSignalStore(4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		_, _, _, ok := store.Await(ctx, "gate", 0, false)
		done <- ok
	}()
	waitFor(t, func() bool { return len(store.PendingSignals()) == 1 })
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("await after cancel must report ok=false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("await did not return after ctx cancel")
	}
	waitFor(t, func() bool { return len(store.PendingSignals()) == 0 })
}

// TestSignalStoreAwaitTimeout：带 timeout 的等待超时返回 timedOut=true 且 ok=true。
func TestSignalStoreAwaitTimeout(t *testing.T) {
	store := NewSignalStore(4)
	_, timedOut, waited, ok := store.Await(context.Background(), "gate", 30*time.Millisecond, true)
	if !ok || !timedOut {
		t.Fatalf("ok=%v timedOut=%v", ok, timedOut)
	}
	if waited < 20*time.Millisecond {
		t.Fatalf("waited = %v, want >= 20ms", waited)
	}
	waitFor(t, func() bool { return len(store.PendingSignals()) == 0 })
}

// waitFor 轮询等待条件成立（用于观察后台 goroutine 的状态迁移）。
func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition was not met in time")
}

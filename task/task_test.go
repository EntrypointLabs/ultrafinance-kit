package task_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"go.uber.org/goleak"

	"github.com/EntrypointLabs/ultrafinance-kit/task"
)

// TestMain runs the tests and fails if any background goroutines are left running.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// greeting is a small job payload used in tests.
type greeting struct {
	Name string `json:"name"`
}

// newManager builds a Manager connected to a throwaway in-memory Redis.
func newManager(t *testing.T) (*task.Manager, string) {
	t.Helper()
	mr := miniredis.RunT(t)
	m, err := task.NewManagerWithConfig(task.Config{
		RedisAddr:       mr.Addr(),
		Concurrency:     2,
		Queues:          map[string]int{"default": 1},
		ShutdownTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewManagerWithConfig: %v", err)
	}
	return m, mr.Addr()
}

// start starts the Manager and shuts it down when the test ends.
func start(t *testing.T, m *task.Manager) {
	t.Helper()
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := m.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
}

// waitFor keeps checking a condition until it is true or the time runs out.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met before timeout")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestEndToEnd walks the main flow of registering a handler, queueing a job and processing it.
func TestEndToEnd(t *testing.T) {
	t.Run("register enqueue process", func(t *testing.T) {
		m, _ := newManager(t)
		got := make(chan string, 1)
		task.RegisterJSON(m, "greet", func(_ context.Context, g greeting) error {
			got <- g.Name
			return nil
		})
		start(t, m)

		tk, err := task.NewTask("greet", greeting{Name: "ada"})
		if err != nil {
			t.Fatalf("NewTask: %v", err)
		}
		info, err := m.Enqueue(context.Background(), tk)
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if info.ID == "" || info.Queue != "default" || info.AlreadyEnqueued {
			t.Fatalf("unexpected info %+v", info)
		}
		select {
		case name := <-got:
			if name != "ada" {
				t.Fatalf("payload name = %q, want ada", name)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("task was not processed")
		}
	})

	t.Run("shutdown drains active task", func(t *testing.T) {
		m, _ := newManager(t)
		started := make(chan struct{})
		var finished atomic.Bool
		m.Register("slow", func(context.Context, []byte) error {
			close(started)
			time.Sleep(300 * time.Millisecond)
			finished.Store(true)
			return nil
		})
		if err := m.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := m.Enqueue(context.Background(), asynq.NewTask("slow", nil)); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("task did not start")
		}
		if err := m.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if !finished.Load() {
			t.Fatal("Shutdown returned before the active task finished")
		}
		if err := m.Shutdown(context.Background()); err != nil {
			t.Fatalf("second Shutdown: %v", err)
		}
	})
}

// TestManager_IdempotencyKeyDedup checks the same key is queued once and different keys are queued separately.
func TestManager_IdempotencyKeyDedup(t *testing.T) {
	m, _ := newManager(t)
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	ctx := context.Background()

	tk, err := task.NewTask("charge", greeting{Name: "x"})
	if err != nil {
		t.Fatalf("NewTask: %v", err)
	}
	first, err := m.Enqueue(ctx, tk, task.IdempotencyKey("order-1"), task.ProcessIn(time.Hour))
	if err != nil {
		t.Fatalf("first Enqueue: %v", err)
	}
	if first.AlreadyEnqueued || first.ID != task.TaskID("charge", "order-1") {
		t.Fatalf("unexpected first info %+v", first)
	}
	second, err := m.Enqueue(ctx, tk, task.IdempotencyKey("order-1"), task.ProcessIn(time.Hour))
	if err != nil {
		t.Fatalf("second Enqueue: %v", err)
	}
	if !second.AlreadyEnqueued {
		t.Fatalf("second enqueue should report AlreadyEnqueued, got %+v", second)
	}
	other, err := m.Enqueue(ctx, tk, task.IdempotencyKey("order-2"), task.ProcessIn(time.Hour))
	if err != nil {
		t.Fatalf("other Enqueue: %v", err)
	}
	if other.AlreadyEnqueued {
		t.Fatal("different key must not be deduplicated")
	}
	if task.TaskID("charge", "order-1") == task.TaskID("refund", "order-1") {
		t.Fatal("task ID must depend on the type name")
	}
	if _, err := m.Enqueue(ctx, tk, task.IdempotencyKey(" ")); !errors.Is(err, task.ErrEmptyIdempotencyKey) {
		t.Fatalf("empty key error = %v, want ErrEmptyIdempotencyKey", err)
	}
}

// TestFailures checks bad payloads and crashing jobs fail cleanly without being retried or taking the worker down.
func TestFailures(t *testing.T) {
	t.Run("decode error skips retry", func(t *testing.T) {
		m, addr := newManager(t)
		var called atomic.Bool
		task.RegisterJSON(m, "greet", func(context.Context, greeting) error {
			called.Store(true)
			return nil
		})
		start(t, m)

		info, err := m.Enqueue(context.Background(), asynq.NewTask("greet", []byte("not json")), task.MaxRetry(5))
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: addr})
		t.Cleanup(func() { _ = inspector.Close() })
		waitFor(t, 10*time.Second, func() bool {
			ti, err := inspector.GetTaskInfo(info.Queue, info.ID)
			return err == nil && ti.State == asynq.TaskStateArchived
		})
		ti, err := inspector.GetTaskInfo(info.Queue, info.ID)
		if err != nil {
			t.Fatalf("GetTaskInfo: %v", err)
		}
		if ti.Retried != 0 {
			t.Fatalf("retried = %d, want 0", ti.Retried)
		}
		if called.Load() {
			t.Fatal("handler must not run for an undecodable payload")
		}
	})

	t.Run("panic is recovered", func(t *testing.T) {
		m, addr := newManager(t)
		m.Register("boom", func(context.Context, []byte) error { panic("kaboom") })
		start(t, m)

		info, err := m.Enqueue(context.Background(), asynq.NewTask("boom", nil), task.MaxRetry(0))
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: addr})
		t.Cleanup(func() { _ = inspector.Close() })
		waitFor(t, 10*time.Second, func() bool {
			ti, err := inspector.GetTaskInfo(info.Queue, info.ID)
			return err == nil && ti.State == asynq.TaskStateArchived
		})
	})
}

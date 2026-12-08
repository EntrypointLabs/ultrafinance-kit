// Package task queues background jobs on Redis through asynq and runs the handlers that process them.
package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

var (
	ErrSkipRetry      = asynq.SkipRetry
	ErrAlreadyStarted = errors.New("task: manager already started")
)

// These are the default number of parallel workers and the default shutdown wait.
const (
	defaultConcurrency     = 10
	defaultShutdownTimeout = 30 * time.Second
)

// Config holds the Redis connection, worker count, queue priorities, shutdown wait and logger.
type Config struct {
	RedisAddr       string
	RedisPassword   string
	RedisDB         int
	RedisTLS        bool
	Concurrency     int
	Queues          map[string]int
	StrictPriority  bool
	ShutdownTimeout time.Duration
	Logger          *zap.Logger
}

// HandlerFunc is the code that runs a job given its raw data.
type HandlerFunc func(ctx context.Context, payload []byte) error

// Info describes a queued job and whether it was already queued before.
type Info struct {
	ID              string
	Type            string
	Queue           string
	AlreadyEnqueued bool
}

// Manager queues background jobs and runs the workers that process them.
type Manager struct {
	client       *asynq.Client
	redisOpt     asynq.RedisClientOpt
	serverConfig asynq.Config
	logger       *zap.Logger
	closeClient  func() error

	mu       sync.RWMutex
	handlers map[string]HandlerFunc

	lifecycle sync.Mutex
	server    *asynq.Server
}

// NewManager creates a Manager for the given Redis address using default settings.
func NewManager(redisAddr string) (*Manager, error) {
	return NewManagerWithConfig(Config{RedisAddr: redisAddr})
}

// NewManagerWithConfig creates a Manager from full settings, filling in defaults.
func NewManagerWithConfig(cfg Config) (*Manager, error) {
	cfg = cfg.withDefaults()
	redisOpt, err := cfg.redisClientOpt()
	if err != nil {
		return nil, err
	}
	m := &Manager{
		client:   asynq.NewClient(redisOpt),
		redisOpt: redisOpt,
		serverConfig: asynq.Config{
			Concurrency:     cfg.Concurrency,
			Queues:          cfg.Queues,
			StrictPriority:  cfg.StrictPriority,
			ShutdownTimeout: cfg.ShutdownTimeout,
			Logger:          cfg.Logger.Named("asynq").Sugar(),
			LogLevel:        asynq.DebugLevel,
		},
		logger:   cfg.Logger,
		handlers: make(map[string]HandlerFunc),
	}
	m.closeClient = sync.OnceValue(m.client.Close)
	return m, nil
}

// withDefaults fills in worker count, queues, shutdown wait and logger when they are not set.
func (c Config) withDefaults() Config {
	if c.Concurrency <= 0 {
		c.Concurrency = defaultConcurrency
	}
	if len(c.Queues) == 0 {
		c.Queues = map[string]int{"critical": 6, "default": 3, "low": 1}
	} else {
		c.Queues = maps.Clone(c.Queues)
	}
	if c.ShutdownTimeout <= 0 {
		c.ShutdownTimeout = defaultShutdownTimeout
	}
	if c.Logger == nil {
		c.Logger = zap.NewNop()
	}
	return c
}

// redisClientOpt builds the Redis connection settings and checks the address is valid.
func (c Config) redisClientOpt() (asynq.RedisClientOpt, error) {
	host, _, err := net.SplitHostPort(strings.TrimSpace(c.RedisAddr))
	if err != nil {
		return asynq.RedisClientOpt{}, fmt.Errorf("task: invalid redis address: %w", err)
	}
	opt := asynq.RedisClientOpt{Addr: c.RedisAddr, Password: c.RedisPassword, DB: c.RedisDB}
	if c.RedisTLS {
		opt.TLSConfig = pqtls.Config(host)
	}
	return opt, nil
}

// Register links a job type to the code that runs it and panics on a duplicate.
func (m *Manager) Register(typeName string, handler HandlerFunc) {
	if strings.TrimSpace(typeName) == "" || handler == nil {
		panic("task: Register requires a type name and a handler")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.handlers[typeName]; exists {
		panic(fmt.Sprintf("task: handler already registered for type %q", typeName))
	}
	m.handlers[typeName] = handler
}

// RegisterJSON registers a job handler that receives its data already decoded from JSON.
func RegisterJSON[T any](m *Manager, typeName string, handler func(ctx context.Context, payload T) error) {
	m.Register(typeName, func(ctx context.Context, payload []byte) error {
		var v T
		if err := json.Unmarshal(payload, &v); err != nil {
			return fmt.Errorf("task: decode payload: %w: %w", ErrSkipRetry, err)
		}
		return handler(ctx, v)
	})
}

// NewTask builds a job of the given type with its data saved as JSON.
func NewTask(typeName string, payload any, opts ...Option) (*asynq.Task, error) {
	if strings.TrimSpace(typeName) == "" {
		return nil, errors.New("task: type name is empty")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("task: encode payload: %w", err)
	}
	resolved, err := resolve(typeName, opts)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(typeName, body, resolved...), nil
}

// Enqueue adds a job to the queue and reports success if it was already queued.
func (m *Manager) Enqueue(ctx context.Context, t *asynq.Task, opts ...Option) (*Info, error) {
	if t == nil {
		return nil, errors.New("task: task is nil")
	}
	resolved, err := resolve(t.Type(), opts)
	if err != nil {
		return nil, err
	}
	info, err := m.client.EnqueueContext(ctx, t, resolved...)
	switch {
	case errors.Is(err, asynq.ErrTaskIDConflict), errors.Is(err, asynq.ErrDuplicateTask):
		return &Info{Type: t.Type(), AlreadyEnqueued: true}, nil
	case err != nil:
		return nil, fmt.Errorf("task: enqueue: %w", err)
	}
	return &Info{ID: info.ID, Type: info.Type, Queue: info.Queue}, nil
}

// Start begins running workers that pick up and process queued jobs.
func (m *Manager) Start() error {
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	if m.server != nil {
		return ErrAlreadyStarted
	}
	server := asynq.NewServer(m.redisOpt, m.serverConfig)
	if err := server.Start(asynq.HandlerFunc(m.process)); err != nil {
		return fmt.Errorf("task: start: %w", err)
	}
	m.server = server
	return nil
}

// Shutdown waits for running jobs to finish, or for the context to end, then closes the connection.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.lifecycle.Lock()
	server := m.server
	m.lifecycle.Unlock()
	if server == nil {
		return m.closeClient()
	}
	drained := make(chan struct{})
	go func() {
		server.Shutdown()
		close(drained)
	}()
	select {
	case <-drained:
		return m.closeClient()
	case <-ctx.Done():
		return errors.Join(fmt.Errorf("task: shutdown: %w", ctx.Err()), m.closeClient())
	}
}

// process runs the handler for a job, catching crashes and logging failures.
func (m *Manager) process(ctx context.Context, t *asynq.Task) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("task: handler panicked: %v", r)
			m.logFailure(ctx, t, err, zap.StackSkip("stack", 1))
			return
		}
		if err != nil {
			m.logFailure(ctx, t, err)
		}
	}()
	m.mu.RLock()
	handler, ok := m.handlers[t.Type()]
	m.mu.RUnlock()
	if !ok {
		return errors.New("task: no handler registered for type")
	}
	return handler(ctx, t.Payload())
}

// logFailure logs a failed job, as an error if it will not be retried and a warning otherwise.
func (m *Manager) logFailure(ctx context.Context, t *asynq.Task, err error, extra ...zap.Field) {
	id, _ := asynq.GetTaskID(ctx)
	queue, _ := asynq.GetQueueName(ctx)
	retried, _ := asynq.GetRetryCount(ctx)
	maxRetry, _ := asynq.GetMaxRetry(ctx)
	level := zapcore.WarnLevel
	if errors.Is(err, ErrSkipRetry) || retried >= maxRetry {
		level = zapcore.ErrorLevel
	}
	fields := append([]zap.Field{
		zap.String("type", t.Type()),
		zap.String("id", id),
		zap.String("queue", queue),
		zap.Int("retried", retried),
		zap.Int("max_retry", maxRetry),
		zap.Error(err),
	}, extra...)
	m.logger.Log(level, "task failed", fields...)
}

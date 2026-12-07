// Package task queues background jobs on Redis through asynq.
//
// A Manager enqueues typed tasks with options for queue, retries, timeouts,
// scheduling and an idempotency key that drops a duplicate enqueue, and runs
// the handlers that process them.
package task

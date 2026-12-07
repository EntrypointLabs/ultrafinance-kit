// Package upstream sends HTTP calls to a list of endpoints and fails over between them.
//
// Transport tries the primary endpoint first and moves to the next one on a
// connection error or a listed status, cooling a failed endpoint down; only
// calls marked idempotent are retried on another endpoint.
package upstream

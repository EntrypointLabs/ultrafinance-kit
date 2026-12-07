// Package logger builds the zap logger every UltraFinance service logs with.
//
// It picks JSON or console output, tags every line with the service name and
// version, carries the request id and logger through the context, and redacts
// fields whose names look like secrets before they are written.
package logger

// Package logger builds the zap logger every UltraFinance service logs with, tagged with the service name and version.
package logger

import (
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Format is the log output style.
type Format string

// FormatJSON and FormatConsole are the supported log output styles.
const (
	FormatJSON    Format = "json"
	FormatConsole Format = "console"
)

// Config holds the settings for building a logger.
type Config struct {
	Level       zapcore.Level
	Format      Format
	Service     string
	Version     string
	Development bool
}

// New builds a logger that hides secrets and tags every line with the service name and version.
func New(cfg Config) (*zap.Logger, error) {
	zc := zap.NewProductionConfig()
	if cfg.Development {
		zc = zap.NewDevelopmentConfig()
	}
	zc.Level = zap.NewAtomicLevelAt(cfg.Level)
	zc.Encoding = string(FormatJSON)
	if cfg.Format == FormatConsole {
		zc.Encoding = string(FormatConsole)
	}
	zc.EncoderConfig = EncoderConfig()
	return zc.Build(
		zap.WrapCore(NewRedactingCore),
		zap.Fields(zap.String("service", cfg.Service), zap.String("version", cfg.Version)),
	)
}

// EncoderConfig returns the standard log layout with readable timestamps.
func EncoderConfig() zapcore.EncoderConfig {
	enc := zap.NewProductionEncoderConfig()
	enc.EncodeTime = zapcore.ISO8601TimeEncoder
	return enc
}

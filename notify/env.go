// Reads the Slack settings from the environment so a service needs one call: a bot token and one channel per severity.
// With no token the Notifier only logs, so a service still starts; a severity whose channel is empty is only logged.

package notify

import (
	"context"
	"fmt"
	"os"
	"strings"

	"go.uber.org/zap"
)

// Env holds the Slack bot token and the channel each severity is posted to.
type Env struct {
	SlackBotToken   string `env:"SLACK_BOT_TOKEN"`
	ChannelCritical string `env:"SLACK_CHANNEL_CRITICAL"`
	ChannelWarning  string `env:"SLACK_CHANNEL_WARNING"`
	ChannelInfo     string `env:"SLACK_CHANNEL_INFO"`
}

// EnvFromOS reads the settings from the process environment.
func EnvFromOS() Env {
	get := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	return Env{
		SlackBotToken:   get("SLACK_BOT_TOKEN"),
		ChannelCritical: get("SLACK_CHANNEL_CRITICAL"),
		ChannelWarning:  get("SLACK_CHANNEL_WARNING"),
		ChannelInfo:     get("SLACK_CHANNEL_INFO"),
	}
}

// String describes the settings for logs with the token hidden.
func (e Env) String() string {
	token := "unset"
	if e.SlackBotToken != "" {
		token = "set"
	}
	return fmt.Sprintf("notify(token=%s, critical=%s, warning=%s, info=%s)", token, e.ChannelCritical, e.ChannelWarning, e.ChannelInfo)
}

// GoString describes the settings the same way as String so the token stays hidden.
func (e Env) GoString() string {
	return e.String()
}

// channels returns each severity's channel name.
func (e Env) channels() map[Severity]string {
	return map[Severity]string{Critical: e.ChannelCritical, Warning: e.ChannelWarning, Info: e.ChannelInfo}
}

// Routes builds one Slack channel per severity that has a channel set; with no token it returns none.
func (e Env) Routes() (Routes, error) {
	routes := Routes{}
	if strings.TrimSpace(e.SlackBotToken) == "" {
		return routes, nil
	}
	for severity, channel := range e.channels() {
		if strings.TrimSpace(channel) == "" {
			continue
		}
		slack, err := NewSlack(SlackConfig{Token: e.SlackBotToken, Channel: channel})
		if err != nil {
			return nil, err
		}
		routes[severity] = append(routes[severity], slack)
	}
	return routes, nil
}

// Service is a Notifier that can also send what it has queued before the process stops; *Dispatcher and *Log are both one.
type Service interface {
	Notifier
	Close(ctx context.Context) error
}

// Notifier returns a Dispatcher posting to Slack for the named service, or a Log notifier when no token is set, logging which.
func (e Env) Notifier(source string, log *zap.Logger, opts ...Option) (Service, error) {
	if log == nil {
		log = zap.NewNop()
	}
	routes, err := e.Routes()
	if err != nil {
		return nil, err
	}
	if len(routes) == 0 {
		log.Warn("staff notifications are not configured: set SLACK_BOT_TOKEN and SLACK_CHANNEL_* to post them to Slack")
		return NewLog(log), nil
	}
	for _, severity := range Severities {
		if len(routes[severity]) == 0 {
			log.Warn("staff notifications of this severity are only logged: its Slack channel is not set", zap.String("severity", string(severity)))
		}
	}
	return New(source, routes, log, opts...), nil
}

// NewFromEnv reads the environment and returns the ready-to-use Notifier in one call.
func NewFromEnv(source string, log *zap.Logger, opts ...Option) (Service, error) {
	return EnvFromOS().Notifier(source, log, opts...)
}

// The Slack channel: one chat.postMessage call per notice with a bot token, as Block Kit (severity marker and title,
// summary, fields, then service and time) with a plain text fallback for notifications and screen readers. A 429 or
// Slack's ratelimited answer is retried after Retry-After; a bad token or channel is permanent. The token never leaves
// the Authorization header: it is not in errors, logs or String.

package notify

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// These are Slack's Web API address, the post timeout, the reply size read and Block Kit's length and count limits.
const (
	slackAPIURL       = "https://slack.com/api/chat.postMessage"
	slackTimeout      = 10 * time.Second
	slackMaxReply     = 64 << 10
	slackHeaderMax    = 150
	slackSectionMax   = 3000
	slackFieldMax     = 2000
	slackMaxFields    = 10
	slackFallbackMax  = 3000
	slackDefaultRetry = 30 * time.Second
)

// slackRetryable lists Slack error codes worth trying again; every other code is permanent.
var slackRetryable = map[string]bool{"fatal_error": true, "internal_error": true, "service_unavailable": true, "request_timeout": true}

// severityMarker is the Slack emoji and word that open a notice of each severity.
var severityMarker = map[Severity]string{
	Critical: ":rotating_light: Critical",
	Warning:  ":warning: Warning",
	Info:     ":information_source: Info",
}

// SlackConfig holds the bot token, the channel id or name to post to and, for tests, another API address and client.
type SlackConfig struct {
	Token   string
	Channel string
	APIURL  string
	Client  *http.Client
}

// String describes the settings for logs with the token hidden.
func (c SlackConfig) String() string {
	token := "unset"
	if c.Token != "" {
		token = "set"
	}
	return fmt.Sprintf("slack(channel=%s, token=%s)", c.Channel, token)
}

// GoString describes the settings the same way as String so the token stays hidden.
func (c SlackConfig) GoString() string {
	return c.String()
}

// Slack posts notices to one Slack channel through chat.postMessage.
type Slack struct {
	token   string
	channel string
	apiURL  string
	client  *http.Client
}

// NewSlack checks the settings and returns the channel; the token and channel are required.
func NewSlack(cfg SlackConfig) (*Slack, error) {
	if strings.TrimSpace(cfg.Token) == "" || strings.TrimSpace(cfg.Channel) == "" {
		return nil, errors.New("notify: slack token and channel are required")
	}
	apiURL := cmp.Or(cfg.APIURL, slackAPIURL)
	if u, err := url.Parse(apiURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("notify: slack api url must be a full http or https link")
	}
	client := cfg.Client
	if client == nil {
		client = pqtls.Client(slackTimeout)
	}
	return &Slack{token: strings.TrimSpace(cfg.Token), channel: strings.TrimSpace(cfg.Channel), apiURL: apiURL, client: client}, nil
}

// Name says which Slack channel this is, for logs.
func (s *Slack) Name() string {
	return "slack:" + s.channel
}

// slackReply is the part of Slack's answer this channel reads.
type slackReply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// Send posts the notice and turns Slack's answer into nil, a retry-after error, a retryable error or a permanent one.
func (s *Slack) Send(ctx context.Context, n Notice) error {
	body, err := json.Marshal(slackMessage(s.channel, n))
	if err != nil {
		return fmt.Errorf("notify: slack message: %w: %w", ErrPermanent, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("notify: slack request: %w: %w", ErrPermanent, err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("notify: slack post: %w", redactURL(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, slackMaxReply))
	if resp.StatusCode == http.StatusTooManyRequests {
		return &RetryAfterError{Wait: retryAfter(resp.Header.Get("Retry-After")), Err: errors.New("notify: slack rate limited the post")}
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("notify: slack answered %d", resp.StatusCode)
	}
	var reply slackReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("notify: slack answered %d with an unreadable body", resp.StatusCode)
	}
	if reply.OK {
		return nil
	}
	code := cmp.Or(reply.Error, "unknown_error")
	switch {
	case code == "ratelimited" || code == "rate_limited":
		return &RetryAfterError{Wait: retryAfter(resp.Header.Get("Retry-After")), Err: fmt.Errorf("notify: slack refused the post: %s", code)}
	case slackRetryable[code]:
		return fmt.Errorf("notify: slack refused the post: %s", code)
	default:
		return fmt.Errorf("notify: slack refused the post: %s: %w", code, ErrPermanent)
	}
}

// retryAfter reads Slack's Retry-After seconds, falling back to a default when it is missing or unreadable.
func retryAfter(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds < 0 {
		return slackDefaultRetry
	}
	return time.Duration(seconds) * time.Second
}

// redactURL drops the request address from a transport error so only the cause is kept.
func redactURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

// slackMessage builds the chat.postMessage body: channel, fallback text and the Block Kit blocks.
func slackMessage(channel string, n Notice) map[string]any {
	marker := cmp.Or(severityMarker[n.Severity], string(n.Severity))
	blocks := []map[string]any{{
		"type": "header",
		"text": map[string]any{"type": "plain_text", "text": cut(marker+": "+n.Title, slackHeaderMax), "emoji": true},
	}}
	if n.Summary != "" {
		blocks = append(blocks, map[string]any{"type": "section", "text": mrkdwn(cut(escape(n.Summary), slackSectionMax))})
	}
	if len(n.Fields) > 0 {
		fields := make([]map[string]any, 0, min(len(n.Fields), slackMaxFields))
		for _, f := range n.Fields[:min(len(n.Fields), slackMaxFields)] {
			fields = append(fields, mrkdwn(cut("*"+escape(f.Label)+"*\n"+escape(f.Value), slackFieldMax)))
		}
		blocks = append(blocks, map[string]any{"type": "section", "fields": fields})
	}
	footer := []string{"*Service:* " + escape(n.Source), slackTime(n.At)}
	if isWebLink(n.Link) {
		footer = append(footer, "<"+n.Link+"|Open>")
	}
	blocks = append(blocks, map[string]any{"type": "context", "elements": []map[string]any{mrkdwn(strings.Join(footer, "  |  "))}})
	return map[string]any{"channel": channel, "text": fallback(n), "blocks": blocks}
}

// fallback is the plain text Slack shows in notifications and reads to screen readers.
func fallback(n Notice) string {
	text := fmt.Sprintf("[%s] %s: %s", strings.ToUpper(string(n.Severity)), n.Source, n.Title)
	if n.Summary != "" {
		text += ". " + n.Summary
	}
	return cut(escape(text), slackFallbackMax)
}

// slackTime shows the notice time in each reader's own time zone, with UTC text where Slack cannot.
func slackTime(at time.Time) string {
	return fmt.Sprintf("<!date^%d^{date_short_pretty} {time_secs}|%s>", at.Unix(), at.UTC().Format(time.RFC3339))
}

// mrkdwn wraps text as a Slack mrkdwn text object.
func mrkdwn(text string) map[string]any {
	return map[string]any{"type": "mrkdwn", "text": text}
}

// escape replaces the three characters Slack reads as markup, so caller text cannot ping or link.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// cut shortens text to at most limit characters, marking the cut with an ellipsis.
func cut(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-1]) + "…"
}

// isWebLink reports whether s is a full http or https link with no characters that would break Slack's link markup.
func isWebLink(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && !strings.ContainsAny(s, "<>| ")
}

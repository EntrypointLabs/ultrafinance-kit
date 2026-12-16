// Tests the rules the package must keep: every send carries its retry key, provider failures map to the
// package errors, the API key never leaks, every Spec renders cleanly, data values stay plain text, and the
// Mailer sends the right email from the right address. Resend is replaced by a local test server.

package email

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These are the made-up Resend key the tests look for in errors and the link used as every sample button target.
const (
	testAPIKey = "re_test_4f9d2c7a1b"
	sampleURL  = "https://console.ultrafinance.test/go?token=abc123"
)

// previewDir is the folder the rendered emails are written to for viewing; nothing is written when it is empty.
var previewDir = flag.String("email-preview-dir", "", "folder to write every rendered email into as an HTML file")

// specVariable finds the {{.Variables}} named in a Spec string.
var specVariable = regexp.MustCompile(`\{\{\s*\.(\w+)`)

// fakeResend is a test server standing in for Resend that counts hits and remembers the last request.
type fakeResend struct {
	*httptest.Server
	hits   atomic.Int32
	header atomic.Pointer[http.Header]
	body   atomic.Pointer[map[string]any]
}

// newFakeResend starts a stand-in for Resend that records each request and then answers with reply.
func newFakeResend(t *testing.T, reply http.HandlerFunc) *fakeResend {
	t.Helper()
	f := &fakeResend{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		body := map[string]any{}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode body %q: %v", raw, err)
		}
		header := r.Header.Clone()
		header.Set("X-Test-Target", r.Method+" "+r.URL.Path)
		f.header.Store(&header)
		f.body.Store(&body)
		reply(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

// replyJSON builds a Resend reply with the given status and JSON body.
func replyJSON(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// newTestSender builds a Resend sender that talks to the stand-in server instead of the real Resend.
func newTestSender(t *testing.T, f *fakeResend, timeout time.Duration) *ResendSender {
	t.Helper()
	sender, err := NewResendSender(ResendConfig{APIKey: testAPIKey, Timeout: timeout})
	if err != nil {
		t.Fatalf("new sender: %v", err)
	}
	base, err := url.Parse(f.URL + "/")
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	sender.client.BaseURL = base
	return sender
}

// testMessage returns a complete message ready to send.
func testMessage() Message {
	return Message{
		From:           "UltraFinance <notifications@ultrafinance.test>",
		To:             "ada@example.com",
		ReplyTo:        "support@ultrafinance.test",
		Subject:        "Hello",
		HTML:           "<p>Hello</p>",
		Text:           "Hello",
		IdempotencyKey: "org-invite/7",
	}
}

// testConfig returns brand settings that point at test addresses and show one social account.
func testConfig() Config {
	assets := "https://assets.ultrafinance.test/email/"
	return Config{
		AppURL:         "https://console.ultrafinance.test/",
		AssetURL:       assets,
		From:           "UltraFinance <notifications@ultrafinance.test>",
		SecurityFrom:   "UltraFinance Security <security@ultrafinance.test>",
		ReplyTo:        "support@ultrafinance.test",
		CompanyName:    "UltraFinance Labs Ltd",
		CompanyAddress: "1 Test Street, Lagos",
		Socials:        []Social{NewSocial(assets, "X", "https://x.com/ultrafinance")},
	}
}

// specVariables lists every variable a Spec mentions, apart from the two that are always filled in.
func specVariables(spec Spec) []string {
	texts := append([]string{spec.Subject, spec.Preheader, spec.Heading, spec.Code, spec.CTA, spec.URL, spec.Note, spec.Reason}, spec.Body...)
	for _, fact := range spec.Facts {
		texts = append(texts, fact.Label, fact.Value)
	}
	var names []string
	for _, match := range specVariable.FindAllStringSubmatch(strings.Join(texts, "\n"), -1) {
		builtIn := match[1] == "Brand" || match[1] == "AppURL"
		if !builtIn && !slices.Contains(names, match[1]) {
			names = append(names, match[1])
		}
	}
	return names
}

// sampleData returns a recognisable value for each named variable, with a real link for URL.
func sampleData(names []string) map[string]any {
	data := make(map[string]any, len(names))
	for _, name := range names {
		data[name] = "Sample " + name
	}
	if _, ok := data["URL"]; ok {
		data["URL"] = sampleURL
	}
	return data
}

// assertClean fails the test when a rendered email has leftover template marks, a blank detail row or could not be sent.
func assertClean(t *testing.T, out Rendered) {
	t.Helper()
	for _, part := range []string{out.Subject, out.HTML, out.Text} {
		for _, leftover := range []string{"{{", "}}", "<no value>", "ZgotmplZ", "**"} {
			if strings.Contains(part, leftover) {
				t.Fatalf("leftover %q in:\n%s", leftover, part)
			}
		}
	}
	if strings.Contains(out.Text, ": \n") || strings.Contains(out.Text, ":\n") {
		t.Fatalf("blank row in text:\n%s", out.Text)
	}
	msg := Message{From: out.From, To: "ada@example.com", Subject: out.Subject, HTML: out.HTML, Text: out.Text, IdempotencyKey: "k"}
	if err := msg.validate(); err != nil {
		t.Fatalf("rendered email cannot be sent: %v", err)
	}
}

// writePreview saves a rendered email as an HTML file when a preview folder was asked for.
func writePreview(t *testing.T, name string, out Rendered) {
	t.Helper()
	if *previewDir == "" {
		return
	}
	if err := os.MkdirAll(*previewDir, 0o750); err != nil {
		t.Fatalf("create preview folder: %v", err)
	}
	path := filepath.Join(*previewDir, strings.ReplaceAll(name, "/", "__")+".html")
	if err := os.WriteFile(path, []byte(out.HTML), 0o600); err != nil {
		t.Fatalf("write preview: %v", err)
	}
}

// TestResendSender checks every send carries its retry key, failures map to the package errors and the API key never leaks.
func TestResendSender(t *testing.T) {
	t.Run("sends the retry key, sender, reply address and both bodies", func(t *testing.T) {
		t.Parallel()
		resend := newFakeResend(t, replyJSON(http.StatusOK, `{"id":"email-1"}`))

		id, err := newTestSender(t, resend, 0).Send(t.Context(), testMessage())

		if err != nil || id != "email-1" {
			t.Fatalf("send = %q, %v", id, err)
		}
		header, body := *resend.header.Load(), *resend.body.Load()
		if got := header.Get("X-Test-Target"); got != "POST /emails" {
			t.Fatalf("target = %q", got)
		}
		if got := header.Get("Idempotency-Key"); got != "org-invite/7" {
			t.Fatalf("idempotency key = %q", got)
		}
		if got := header.Get("Authorization"); got != "Bearer "+testAPIKey {
			t.Fatalf("authorization = %q", got)
		}
		want := map[string]any{
			"from":     "UltraFinance <notifications@ultrafinance.test>",
			"to":       []any{"ada@example.com"},
			"subject":  "Hello",
			"html":     "<p>Hello</p>",
			"text":     "Hello",
			"reply_to": "support@ultrafinance.test",
		}
		if fmt.Sprint(body) != fmt.Sprint(want) {
			t.Fatalf("body = %v, want %v", body, want)
		}
	})

	t.Run("a message without a retry key is never sent", func(t *testing.T) {
		t.Parallel()
		resend := newFakeResend(t, replyJSON(http.StatusOK, `{"id":"email-1"}`))
		msg := testMessage()
		msg.IdempotencyKey = " "

		_, err := newTestSender(t, resend, 0).Send(t.Context(), msg)

		if !errors.Is(err, ErrInvalidMessage) || resend.hits.Load() != 0 {
			t.Fatalf("err = %v, hits = %d", err, resend.hits.Load())
		}
	})

	failures := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"too many requests", http.StatusTooManyRequests, `{"name":"rate_limit_exceeded","message":"Too many requests."}`, ErrRateLimited},
		{"quota used up", http.StatusTooManyRequests, `{"name":"daily_quota_exceeded","message":"quota"}`, ErrRateLimited},
		{"provider error", http.StatusInternalServerError, `{"name":"application_error","message":"boom"}`, ErrUnavailable},
		{"provider down", http.StatusServiceUnavailable, `{"name":"service_unavailable","message":"down"}`, ErrUnavailable},
		{"same key still in flight", http.StatusConflict, `{"name":"concurrent_idempotent_requests","message":"busy"}`, ErrUnavailable},
		{"key reused for another message", http.StatusConflict, `{"name":"invalid_idempotent_request","message":"used"}`, ErrIdempotencyKeyReused},
		{"key reused is a refusal", http.StatusConflict, `{"name":"invalid_idempotent_request","message":"used"}`, ErrRefused},
		{"bad api key", http.StatusUnauthorized, `{"name":"validation_error","message":"API key is invalid"}`, ErrUnauthorized},
		{"domain not verified", http.StatusForbidden, `{"name":"validation_error","message":"domain is not verified"}`, ErrUnauthorized},
		{"invalid field", http.StatusBadRequest, `{"name":"validation_error","message":"bad field"}`, ErrRefused},
		{"missing field", http.StatusUnprocessableEntity, `{"name":"missing_required_field","message":"missing"}`, ErrRefused},
	}
	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resend := newFakeResend(t, replyJSON(tt.status, tt.body))

			_, err := newTestSender(t, resend, 0).Send(t.Context(), testMessage())

			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			retryable := errors.Is(err, ErrRateLimited) || errors.Is(err, ErrUnavailable)
			if retryable && errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v is both retryable and refused", err)
			}
		})
	}

	t.Run("a slow provider times out as unavailable", func(t *testing.T) {
		t.Parallel()
		resend := newFakeResend(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })

		_, err := newTestSender(t, resend, 50*time.Millisecond).Send(t.Context(), testMessage())

		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want %v", err, ErrUnavailable)
		}
	})

	t.Run("a caller that gives up gets its own cancellation back", func(t *testing.T) {
		t.Parallel()
		resend := newFakeResend(t, replyJSON(http.StatusOK, `{"id":"email-1"}`))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := newTestSender(t, resend, 0).Send(ctx, testMessage())

		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("the api key never appears in errors or printed config", func(t *testing.T) {
		t.Parallel()
		echo := newFakeResend(t, func(w http.ResponseWriter, r *http.Request) {
			replyJSON(http.StatusBadRequest, `{"name":"validation_error","message":"got `+r.Header.Get("Authorization")+`"}`)(w, r)
		})
		limited := newFakeResend(t, func(w http.ResponseWriter, r *http.Request) {
			replyJSON(http.StatusTooManyRequests, `{"message":"slow down `+r.Header.Get("Authorization")+`"}`)(w, r)
		})
		gone := newFakeResend(t, replyJSON(http.StatusOK, `{}`))
		goneSender := newTestSender(t, gone, 0)
		goneSender.client.BaseURL.Path = "/" + testAPIKey + "/"
		gone.Close()
		cfg := ResendConfig{APIKey: testAPIKey}
		printed := []string{fmt.Sprintf("%v %+v %#v %s", cfg, cfg, cfg, cfg)}
		for _, sender := range []*ResendSender{newTestSender(t, echo, 0), newTestSender(t, limited, 0), goneSender} {
			_, err := sender.Send(t.Context(), testMessage())
			if err == nil {
				t.Fatal("expected an error")
			}
			printed = append(printed, err.Error(), fmt.Sprintf("%+v %#v", err, err))
		}
		for _, text := range printed {
			if strings.Contains(text, testAPIKey) {
				t.Fatalf("api key leaked in %q", text)
			}
		}
	})
}

// TestNotConfigured checks a service without an API key can tell, and gets a sender that refuses instead of crashing.
func TestNotConfigured(t *testing.T) {
	t.Parallel()
	if _, err := NewResendSender(ResendConfig{}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("new sender err = %v, want %v", err, ErrNotConfigured)
	}
	mailer, err := NewMailer(NewDisabledSender(), testConfig())
	if err != nil {
		t.Fatalf("new mailer: %v", err)
	}
	_, err = mailer.Send(t.Context(), "ada@example.com", "sign-in/1", "new_sign_in", map[string]any{"Device": "Chrome on macOS"})
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("send err = %v, want %v", err, ErrNotConfigured)
	}
}

// TestSpecs checks every email renders cleanly with all of its variables and with only the required ones, from the right sender.
func TestSpecs(t *testing.T) {
	for name, spec := range Specs {
		t.Run(name, func(t *testing.T) {
			names := specVariables(spec)
			for _, required := range spec.Required {
				if !slices.Contains(names, required) {
					t.Fatalf("required variable %q is never used", required)
				}
			}
			full, err := Render(testConfig(), name, sampleData(names))
			if err != nil {
				t.Fatalf("render with every variable: %v", err)
			}
			assertClean(t, full)
			writePreview(t, name, full)
			wantFrom := "UltraFinance <notifications@ultrafinance.test>"
			if spec.Security {
				wantFrom = "UltraFinance Security <security@ultrafinance.test>"
			}
			if full.From != wantFrom {
				t.Fatalf("from = %q, want %q", full.From, wantFrom)
			}
			for _, variable := range names {
				value := strings.ReplaceAll(fmt.Sprint(sampleData(names)[variable]), "&", "&amp;")
				if !strings.Contains(full.HTML, value) {
					t.Fatalf("variable %q does not appear in the email", variable)
				}
			}

			bare, err := Render(testConfig(), name, sampleData(spec.Required))
			if err != nil {
				t.Fatalf("render with only required variables: %v", err)
			}
			assertClean(t, bare)
		})
	}
}

// TestRender checks data values stay plain text, bad links and names are refused and tailored names fall back.
func TestRender(t *testing.T) {
	invite := func() map[string]any {
		return map[string]any{
			"Inviter": "{{.Brand}} **Eve**",
			"Org":     "<script>alert(1)</script> & Sons\r\nBcc: thief@example.com",
			"Role":    "admin",
			"URL":     sampleURL,
		}
	}

	t.Run("a value cannot act as template syntax, bold marks, html or a new line", func(t *testing.T) {
		t.Parallel()
		out, err := Render(testConfig(), "invitation", invite())
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		wantSubject := "{{.Brand}} **Eve** invited you to <script>alert(1)</script> & Sons Bcc: thief@example.com"
		if out.Subject != wantSubject {
			t.Fatalf("subject = %q", out.Subject)
		}
		if strings.Contains(out.HTML, "<script>") || !strings.Contains(out.HTML, "&lt;script&gt;alert(1)&lt;/script&gt; &amp; Sons Bcc: thief@example.com") {
			t.Fatalf("html not escaped:\n%s", out.HTML)
		}
		if !strings.Contains(out.HTML, ">{{.Brand}} **Eve**</b>") || strings.Count(out.HTML, "<b ") != 2 {
			t.Fatalf("value changed the bold runs:\n%s", out.HTML)
		}
		if !strings.Contains(out.Text, "{{.Brand}} **Eve** invited you to join <script>alert(1)</script> & Sons Bcc: thief@example.com on UltraFinance.\n") {
			t.Fatalf("text body changed the value:\n%s", out.Text)
		}
		if strings.Contains(out.Text, "\nBcc:") {
			t.Fatalf("value added a line to the text body:\n%s", out.Text)
		}
		if !strings.Contains(out.HTML, `href="https://console.ultrafinance.test/go?token=abc123"`) || !strings.Contains(out.Text, "Accept Invitation: "+sampleURL+"\n") {
			t.Fatalf("button link missing:\n%s", out.Text)
		}
	})

	refused := []struct {
		name   string
		spec   string
		change func(data map[string]any)
		names  string
	}{
		{"a script link", "invitation", func(data map[string]any) { data["URL"] = "javascript:alert(1)" }, "button link"},
		{"a link with a space", "invitation", func(data map[string]any) { data["URL"] = "https://a.test/x https://evil.test" }, "button link"},
		{"a missing required variable", "invitation", func(data map[string]any) { delete(data, "Role") }, "Role"},
		{"a blank required variable", "invitation", func(data map[string]any) { data["Role"] = " \n" }, "Role"},
		{"an unknown name", "no_such_email", func(map[string]any) {}, "no_such_email"},
		{"an unknown name with a suffix", "no_such_email/perps", func(map[string]any) {}, "no_such_email/perps"},
	}
	for _, tt := range refused {
		t.Run(tt.name+" is refused", func(t *testing.T) {
			t.Parallel()
			data := invite()
			tt.change(data)
			_, err := Render(testConfig(), tt.spec, data)
			if !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), tt.names) {
				t.Fatalf("err = %v, want %v naming %q", err, ErrInvalidMessage, tt.names)
			}
		})
	}

	t.Run("a tailored name uses its own wording and any other suffix falls back", func(t *testing.T) {
		t.Parallel()
		data := map[string]any{"App": "Kora Trade", "Capability": "Perps"}
		tailored, err := Render(testConfig(), "capability_restored/copy_trading", data)
		if err != nil || tailored.Subject != "Copy trading is available again for Kora Trade" {
			t.Fatalf("tailored = %q, %v", tailored.Subject, err)
		}
		fallback, err := Render(testConfig(), "capability_restored/perps", data)
		if err != nil || fallback.Subject != "Perps is available again for Kora Trade" {
			t.Fatalf("fallback = %q, %v", fallback.Subject, err)
		}
	})

	t.Run("the footer links to the docs for help and leaves out a link with no address", func(t *testing.T) {
		t.Parallel()
		data := map[string]any{"Device": "Chrome on macOS"}
		out, err := Render(testConfig(), "new_sign_in", data)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		if !strings.HasSuffix(out.Text, "\nHelp: https://docs.ultrafinance.xyz\n") || strings.Contains(out.Text, "Security:") || strings.Contains(out.Text, "Privacy:") {
			t.Fatalf("text footer links:\n%s", out.Text)
		}
		if !strings.Contains(out.HTML, `href="https://docs.ultrafinance.xyz"`) || strings.Contains(out.HTML, `href=""`) || strings.Contains(out.HTML, "&middot;") {
			t.Fatalf("html footer links:\n%s", out.HTML)
		}
		cfg := testConfig()
		cfg.SecurityURL, cfg.PrivacyURL = "https://ultrafinance.test/security", "https://ultrafinance.test/privacy"
		out, err = Render(cfg, "new_sign_in", data)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		wantText := "Help: https://docs.ultrafinance.xyz\nSecurity: https://ultrafinance.test/security\nPrivacy: https://ultrafinance.test/privacy\n"
		if !strings.HasSuffix(out.Text, wantText) || strings.Count(out.HTML, "&middot;") != 2 {
			t.Fatalf("footer with every link set:\n%s", out.Text)
		}
		cfg.PrivacyURL = "ultrafinance.test/privacy"
		if _, err := Render(cfg, "new_sign_in", data); err == nil || !strings.Contains(err.Error(), "privacy url") {
			t.Fatalf("err = %v, want the privacy url refused", err)
		}
	})

	t.Run("data cannot replace the console address or the brand", func(t *testing.T) {
		t.Parallel()
		data := map[string]any{"Device": "Chrome on macOS", "AppURL": "https://evil.test", "Brand": "Evil"}
		out, err := Render(testConfig(), "new_sign_in", data)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		if strings.Contains(out.HTML+out.Text+out.Subject, "vil") || !strings.Contains(out.Text, "Review Sessions: https://console.ultrafinance.test/account/security\n") {
			t.Fatalf("built-in values were replaced:\n%s", out.Text)
		}
	})
}

// TestMailer checks one call sends the named email from the right address under the caller's key, and repeats are harmless.
func TestMailer(t *testing.T) {
	t.Parallel()
	sender := NewMemorySender()
	mailer, err := NewMailer(sender, testConfig())
	if err != nil {
		t.Fatalf("new mailer: %v", err)
	}
	data := map[string]any{"App": "Kora Trade", "Key": "sk_live_...9f2c", "Org": "Kora Labs"}

	first, err := mailer.Send(t.Context(), "ada@example.com", "api-key-created/42", "api_key_created", data)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	again, err := mailer.Send(t.Context(), "ada@example.com", "api-key-created/42", "api_key_created", data)
	if err != nil || again != first {
		t.Fatalf("repeat = %q, %v, want %q", again, err, first)
	}
	sent := sender.Messages()
	if len(sent) != 1 {
		t.Fatalf("messages = %d, want 1", len(sent))
	}
	want := Message{
		From:           "UltraFinance Security <security@ultrafinance.test>",
		To:             "ada@example.com",
		ReplyTo:        "support@ultrafinance.test",
		Subject:        "A secret API key was created for Kora Trade",
		HTML:           sent[0].HTML,
		Text:           sent[0].Text,
		IdempotencyKey: "api-key-created/42",
	}
	if !reflect.DeepEqual(sent[0], want) || !strings.Contains(sent[0].Text, "Key: sk_live_...9f2c\n") {
		t.Fatalf("message = %+v", sent[0])
	}

	data["Key"] = "sk_live_...0000"
	_, err = mailer.Send(t.Context(), "ada@example.com", "api-key-created/42", "api_key_created", data)
	if !errors.Is(err, ErrIdempotencyKeyReused) || !errors.Is(err, ErrRefused) {
		t.Fatalf("reused key err = %v", err)
	}
	if _, err := mailer.Send(t.Context(), "ada@example.com", "", "api_key_created", data); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("missing key err = %v", err)
	}
	sender.FailWith(ErrUnavailable)
	if _, err := mailer.Send(t.Context(), "ada@example.com", "api-key-created/43", "api_key_created", data); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("forced failure err = %v", err)
	}
	if got := len(sender.Messages()); got != 1 {
		t.Fatalf("messages after failures = %d, want 1", got)
	}

	for _, bad := range []Config{{AppURL: "javascript:alert(1)"}, {From: "not an address"}, {Socials: []Social{{Name: "X", URL: "x.com"}}}} {
		if _, err := NewMailer(sender, bad); err == nil {
			t.Fatalf("config %+v was accepted", bad)
		}
	}
	if _, err := NewMailer(nil, testConfig()); err == nil {
		t.Fatal("a mailer without a sender was accepted")
	}
}

// TestEnv checks settings come from the environment, a missing API key refuses sends, and socials appear only when set.
func TestEnv(t *testing.T) {
	t.Setenv("RESEND_API_KEY", "")
	t.Setenv("UF_BRAND_NAME", "Kora")
	t.Setenv("UF_APP_URL", "https://console.kora.test/")
	t.Setenv("UF_EMAIL_FROM", "Kora <hello@kora.test>")
	t.Setenv("UF_SOCIAL_X_URL", "https://x.com/kora")
	t.Setenv("UF_SOCIAL_GITHUB_URL", "")
	settings := EnvFromOS()
	cfg := settings.Config()
	if cfg.Brand != "Kora" || cfg.AppURL != "https://console.kora.test" || cfg.From != "Kora <hello@kora.test>" {
		t.Fatalf("settings not read from the environment: %+v", cfg)
	}
	if cfg.SecurityFrom != defaultSecurityFrom {
		t.Fatalf("unset sender = %q, want the default", cfg.SecurityFrom)
	}
	if len(cfg.Socials) != 1 || cfg.Socials[0].Name != "X" || cfg.Socials[0].Icon != defaultAssetURL+"/social-x.png" {
		t.Fatalf("socials = %+v, want only X", cfg.Socials)
	}
	mailer, err := NewMailerFromEnv()
	if err != nil {
		t.Fatalf("mailer without an API key must still build: %v", err)
	}
	_, err = mailer.Send(context.Background(), "ada@example.com", "k1", BusinessVerified, map[string]any{"Org": "Kora"})
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("send without an API key = %v, want ErrNotConfigured", err)
	}
	t.Setenv("RESEND_API_KEY", testAPIKey)
	if strings.Contains(fmt.Sprintf("%v %+v %#v", EnvFromOS(), EnvFromOS(), EnvFromOS()), testAPIKey) {
		t.Fatal("printing the settings leaked the API key")
	}
	if sender, err := EnvFromOS().Sender(); err != nil || fmt.Sprintf("%T", sender) != "*email.ResendSender" {
		t.Fatalf("sender with an API key = %T, %v", sender, err)
	}
}

// TestOwnSpecs checks a service can replace or add an email's wording without touching the built-in catalogue.
func TestOwnSpecs(t *testing.T) {
	sender := NewMemorySender()
	mailer, err := NewMailer(sender, Config{Specs: map[string]Spec{
		BusinessVerified: {Required: []string{"Org"}, Subject: "Welcome aboard, {{.Org}}", Heading: "Welcome", Reason: "Own wording."},
		"trial_ending":   {Subject: "Your trial ends soon", Heading: "Trial Ending", Reason: "Own email."},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for name, subject := range map[string]string{BusinessVerified: "Welcome aboard, Kora", "trial_ending": "Your trial ends soon"} {
		if _, err := mailer.Send(context.Background(), "ada@example.com", name, name, map[string]any{"Org": "Kora"}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := sender.Messages()[len(sender.Messages())-1].Subject; got != subject {
			t.Fatalf("%s subject = %q, want %q", name, got, subject)
		}
	}
	if Specs[BusinessVerified].Subject != "{{.Org}} is verified" {
		t.Fatal("the built-in wording was changed")
	}
	if _, ok := Specs["trial_ending"]; ok {
		t.Fatal("a service's own email leaked into the built-in catalogue")
	}
}

// TestCodeStaysOutOfSubject checks a one-time code never appears in the subject or the inbox preview line of any email.
func TestCodeStaysOutOfSubject(t *testing.T) {
	for name, spec := range Specs {
		if strings.Contains(spec.Subject+spec.Preheader, "{{.Code}}") {
			t.Errorf("%s puts the code in its subject or preview line", name)
		}
	}
}

// TestSignInCode checks the sign-in code email shows the code and its lifetime in both bodies, keeps the code out of the subject and has no button.
func TestSignInCode(t *testing.T) {
	t.Parallel()
	out, err := Render(testConfig(), SignInCode, map[string]any{"Code": "042917", "ExpiresIn": "10 minutes"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	assertClean(t, out)
	if out.Subject != "Your UltraFinance code" {
		t.Fatalf("subject = %q", out.Subject)
	}
	if out.From != "UltraFinance <notifications@ultrafinance.test>" {
		t.Fatalf("from = %q", out.From)
	}
	if !strings.Contains(out.Text, "Code: 042917\n") || !strings.Contains(out.HTML, ">042917</td>") {
		t.Fatalf("code missing:\n%s", out.Text)
	}
	if !strings.Contains(out.Text, "It expires in 10 minutes.") || !strings.Contains(out.Text, "you can ignore this email") {
		t.Fatalf("lifetime or ignore note missing:\n%s", out.Text)
	}
	if strings.Contains(out.Subject, "042917") || strings.Contains(out.HTML, "#2d63f5") {
		t.Fatalf("code in subject or a button rendered:\n%s", out.HTML)
	}
	if _, err := Render(testConfig(), SignInCode, map[string]any{"Code": "042917"}); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("err = %v, want %v without ExpiresIn", err, ErrInvalidMessage)
	}
}

// TestAttachments checks files are optional, reach the provider intact, are refused when unsafe, and change what a retry key stands for.
func TestAttachments(t *testing.T) {
	statement := Attachment{Filename: "statement.pdf", ContentType: "application/pdf", Content: []byte("%PDF-1.7 sample")}
	resendAPI := newFakeResend(t, replyJSON(http.StatusOK, `{"id":"email_1"}`))
	msg := testMessage()
	msg.Attachments = []Attachment{statement}
	if _, err := newTestSender(t, resendAPI, time.Second).Send(t.Context(), msg); err != nil {
		t.Fatalf("send with a file: %v", err)
	}
	sent, _ := (*resendAPI.body.Load())["attachments"].([]any)
	if len(sent) != 1 {
		t.Fatalf("attachments sent to the provider = %v, want one", sent)
	}
	file, _ := sent[0].(map[string]any)
	if file["filename"] != "statement.pdf" || file["content_type"] != "application/pdf" || file["content"] == nil {
		t.Fatalf("attachment sent to the provider = %v", file)
	}

	memory := NewMemorySender()
	mailer, err := NewMailer(memory, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"Org": "Kora Labs"}
	if _, err := mailer.Send(t.Context(), "ada@example.com", "verified/1", BusinessVerified, data); err != nil {
		t.Fatalf("send without a file: %v", err)
	}
	if _, err := mailer.Send(t.Context(), "ada@example.com", "verified/2", BusinessVerified, data, statement); err != nil {
		t.Fatalf("send with a file: %v", err)
	}
	got := memory.Messages()
	if len(got[0].Attachments) != 0 || len(got[1].Attachments) != 1 || string(got[1].Attachments[0].Content) != "%PDF-1.7 sample" {
		t.Fatalf("attachments kept = %d and %d", len(got[0].Attachments), len(got[1].Attachments))
	}
	if _, err := mailer.Send(t.Context(), "ada@example.com", "verified/1", BusinessVerified, data, statement); !errors.Is(err, ErrIdempotencyKeyReused) {
		t.Fatalf("same key with a file added = %v, want ErrIdempotencyKeyReused", err)
	}

	tooMany := make([]Attachment, maxAttachments+1)
	for i := range tooMany {
		tooMany[i] = Attachment{Filename: fmt.Sprintf("file-%d.txt", i), Content: []byte("x")}
	}
	refused := map[string][]Attachment{
		"no name":        {{Content: []byte("x")}},
		"folder in name": {{Filename: "../secrets.txt", Content: []byte("x")}},
		"line break":     {{Filename: "a\r\nBcc: x@y.z", Content: []byte("x")}},
		"empty file":     {{Filename: "empty.pdf"}},
		"bad type":       {{Filename: "a.pdf", ContentType: "not a type", Content: []byte("x")}},
		"same name":      {statement, statement},
		"too many":       tooMany,
		"too large":      {{Filename: "big.bin", Content: make([]byte, maxAttachmentBytes+1)}},
	}
	for name, files := range refused {
		if _, err := mailer.Send(t.Context(), "ada@example.com", "refused/"+name, BusinessVerified, data, files...); !errors.Is(err, ErrInvalidMessage) {
			t.Errorf("%s = %v, want ErrInvalidMessage", name, err)
		}
	}
	if len(memory.Messages()) != 2 {
		t.Fatalf("a refused email was sent: %d messages", len(memory.Messages()))
	}
}

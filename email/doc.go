// Package email sends the transactional emails UltraFinance services send to
// businesses: one shared design, a catalogue of named emails written as plain
// wording, and one call that renders and sends any of them safely.
//
// # How it works
//
// Sending. A Sender sends one Message and returns the provider's ID for it.
// NewResendSender sends through Resend, NewMemorySender keeps messages in
// memory, and NewDisabledSender refuses everything with ErrNotConfigured so a
// service without an API key still starts. Every Message must carry an
// idempotency key; Resend remembers a key for 24 hours and answers a repeat
// with the first result instead of sending again. Failures come back as the
// package errors (ErrRateLimited, ErrUnavailable, ErrUnauthorized, ErrRefused,
// ErrIdempotencyKeyReused, ErrInvalidMessage) so a service can decide whether
// to try again, and the API key never appears in them.
//
// One call. A service builds a Mailer once, from the environment or from a
// Sender and the brand Config, and then calls Mailer.Send with the recipient, the idempotency key, the name
// of the email and its data. Render does the same without sending.
//
// The emails. Each email is a Spec in the Specs map: plain strings with
// {{.Variables}} in them. Render fills the variables and pours the result into
// a single responsive HTML layout and a plain-text twin, both built into the
// kit. Brand and AppURL are available in every Spec without being passed. A
// Spec marked Security goes out from Config.SecurityFrom, the rest from
// Config.From; Config.ReplyTo, when set, is where replies go.
//
// Tailoring. A name may carry a suffix after "/". Render looks for the exact
// name first and falls back to the part before the slash, so
// "capability_approved/copy_trading" has its own wording while every other
// capability uses "capability_approved" with Capability passed as the
// customer-facing name ("Perps", "Spot", "Prediction markets", "Copy
// trading", "Pooled settlement"). Add a Spec to tailor; delete it to fall
// back.
//
// Wording rules. In a Body paragraph, text between **double asterisks** is
// bold. A variable that is not passed renders as empty, and a detail row whose
// value is empty is dropped, so optional rows need no special handling. A
// variable listed in Required must be passed and non-empty. A Fact marked Bad
// is shown in red and is for failures only. Preheader is the grey preview line
// in the inbox, CTA and URL are the button's label and target, ShowURL also
// prints the link under the button, Note is the quiet line under a rule and
// Reason is the footer line saying why the person received the email.
//
// Safety. Data values are treated as text only: each is cut down to a single
// line, filled into the Spec once and never read as template syntax or bold
// marks, and the HTML layout escapes it. A button link must be a full http or
// https link. An unknown name, a missing required variable or a bad link is
// refused with ErrInvalidMessage before anything is sent.
//
// Configuration. Every setting comes from the environment. Env lists them
// with their variable names (RESEND_API_KEY, UF_BRAND_NAME, UF_APP_URL,
// UF_EMAIL_ASSET_URL, UF_EMAIL_FROM, UF_EMAIL_SECURITY_FROM,
// UF_EMAIL_REPLY_TO, UF_HELP_URL, UF_SECURITY_URL, UF_PRIVACY_URL,
// UF_COMPANY_NAME, UF_COMPANY_ADDRESS and UF_SOCIAL_<NAME>_URL for X,
// LinkedIn, GitHub, Telegram, Discord, YouTube and Instagram). A service calls
// NewMailerFromEnv, or embeds Env in its own config struct so its loader
// fills it and then calls Env.Mailer. Empty settings fall back to the
// UltraFinance defaults (see DefaultConfig), a social account appears in the
// footer only when its link is set, and with no API key the Mailer builds but
// refuses every send with ErrNotConfigured. Config is the same settings as a
// plain struct for code that builds them by hand.
//
// Attachments. Any email may carry files: pass one or more Attachment values
// (a file name, an optional content type and the bytes) after the data in
// Mailer.Send, or set Message.Attachments. They are optional. An email may
// carry at most 10 files and 25 MB in total, a file name must be a plain name
// with no folders, and a file must not be empty; anything else is refused with
// ErrInvalidMessage before sending. The retry key covers the files too, so the
// same key with different files is refused rather than sent twice.
//
// Names. Each email has a constant (Invitation, APIKeyCreated and so on) so a
// service never types a name.
//
// Changing wording. A service that needs different wording, or an email of
// its own, puts a Spec in Config.Specs under the name; those are looked up
// before the built-in ones and leave the shared catalogue untouched.
//
// Assets. The layout expects these PNG files under Config.AssetURL, drawn at
// twice their display size because mail apps do not render SVG: logo.png and
// logo-dark.png (40 x 40, the mark in black and in white; the brandassets
// command draws both from the brand package), and for each social
// account social-<name>.png and social-<name>-dark.png (32 x 32, grey for
// light and for dark mode).
//
// Layout. The HTML page sets no background of its own, so it takes on whatever
// the mail app shows behind it. It is built from tables with inline styles
// because that is what mail apps support; its style block adds a phone layout
// under 600 px and dark colours where the app allows them.
//
// Testing. A service's tests build the Mailer over NewMemorySender, run the
// code under test and read MemorySender.Messages to check who was emailed,
// from which address, under which key and with what wording. FailWith makes
// the next sends fail with a chosen error. Running this package's tests with
// -email-preview-dir=<folder> writes every email as an HTML file for viewing.
package email

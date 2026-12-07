// Reads every email setting from the environment so a service needs no email code of its own beyond one call.
// Env lists each setting with its variable name in an env tag: a service either embeds Env in its own
// config struct and lets its loader fill it, or calls NewMailerFromEnv, which reads the same variables.
// With RESEND_API_KEY empty the Mailer refuses to send instead of stopping the service from starting.

package email

import (
	"os"
	"reflect"
	"strings"
)

// These are the struct tags naming a setting's environment variable and a social account's display name.
const (
	envTag    = "env"
	socialTag = "social"
)

// Env holds every email setting a service reads from its environment; empty ones fall back to the UltraFinance defaults.
type Env struct {
	ResendAPIKey    string `env:"RESEND_API_KEY"`
	Brand           string `env:"UF_BRAND_NAME"`
	AppURL          string `env:"UF_APP_URL"`
	AssetURL        string `env:"UF_EMAIL_ASSET_URL"`
	From            string `env:"UF_EMAIL_FROM"`
	SecurityFrom    string `env:"UF_EMAIL_SECURITY_FROM"`
	ReplyTo         string `env:"UF_EMAIL_REPLY_TO"`
	HelpURL         string `env:"UF_HELP_URL"`
	SecurityURL     string `env:"UF_SECURITY_URL"`
	PrivacyURL      string `env:"UF_PRIVACY_URL"`
	CompanyName     string `env:"UF_COMPANY_NAME"`
	CompanyAddress  string `env:"UF_COMPANY_ADDRESS"`
	SocialX         string `env:"UF_SOCIAL_X_URL" social:"X"`
	SocialLinkedIn  string `env:"UF_SOCIAL_LINKEDIN_URL" social:"LinkedIn"`
	SocialGitHub    string `env:"UF_SOCIAL_GITHUB_URL" social:"GitHub"`
	SocialTelegram  string `env:"UF_SOCIAL_TELEGRAM_URL" social:"Telegram"`
	SocialDiscord   string `env:"UF_SOCIAL_DISCORD_URL" social:"Discord"`
	SocialYouTube   string `env:"UF_SOCIAL_YOUTUBE_URL" social:"YouTube"`
	SocialInstagram string `env:"UF_SOCIAL_INSTAGRAM_URL" social:"Instagram"`
}

// String describes the settings for logs with the API key hidden.
func (e Env) String() string {
	return ResendConfig{APIKey: e.ResendAPIKey}.String()
}

// GoString describes the settings the same way as String so the API key stays hidden.
func (e Env) GoString() string {
	return e.String()
}

// EnvFromOS reads every setting from the process environment using the variable names in Env's tags.
func EnvFromOS() Env {
	var e Env
	fields := reflect.ValueOf(&e).Elem()
	for i := range fields.NumField() {
		name := fields.Type().Field(i).Tag.Get(envTag)
		fields.Field(i).SetString(strings.TrimSpace(os.Getenv(name)))
	}
	return e
}

// Config turns the settings into the brand Config, listing a social account only when its link is set.
func (e Env) Config() Config {
	cfg := Config{
		Brand:          e.Brand,
		AppURL:         e.AppURL,
		AssetURL:       e.AssetURL,
		From:           e.From,
		SecurityFrom:   e.SecurityFrom,
		ReplyTo:        e.ReplyTo,
		HelpURL:        e.HelpURL,
		SecurityURL:    e.SecurityURL,
		PrivacyURL:     e.PrivacyURL,
		CompanyName:    e.CompanyName,
		CompanyAddress: e.CompanyAddress,
	}.withDefaults()
	fields := reflect.ValueOf(e)
	for i := range fields.NumField() {
		name, link := fields.Type().Field(i).Tag.Get(socialTag), strings.TrimSpace(fields.Field(i).String())
		if name != "" && link != "" {
			cfg.Socials = append(cfg.Socials, NewSocial(cfg.AssetURL, name, link))
		}
	}
	return cfg
}

// Sender returns a Resend sender when the API key is set and one that refuses every send when it is not.
func (e Env) Sender() (Sender, error) {
	if strings.TrimSpace(e.ResendAPIKey) == "" {
		return NewDisabledSender(), nil
	}
	return NewResendSender(ResendConfig{APIKey: e.ResendAPIKey})
}

// Mailer builds the ready-to-use Mailer from the settings.
func (e Env) Mailer() (*Mailer, error) {
	sender, err := e.Sender()
	if err != nil {
		return nil, err
	}
	return NewMailer(sender, e.Config())
}

// NewMailerFromEnv reads the environment and returns the ready-to-use Mailer in one call.
func NewMailerFromEnv() (*Mailer, error) {
	return EnvFromOS().Mailer()
}

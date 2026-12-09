// Holds the brand settings every email shares: names, links, the two from addresses, the footer and socials.
// Env fills Config from the environment; empty fields fall back to the UltraFinance defaults and
// the result is checked once, when the Mailer is built or Render is called.

package email

import (
	"cmp"
	"errors"
	"fmt"
	"net/mail"
	"strings"
)

// These are the brand settings used when a Config field is left empty.
const (
	defaultBrand        = "UltraFinance"
	defaultAppURL       = "https://ultrafinance.xyz"
	defaultAssetURL     = "https://ultrafinance.xyz/email"
	defaultFrom         = "UltraFinance <notifications@ultrafinance.xyz>"
	defaultSecurityFrom = "UltraFinance Security <security@ultrafinance.xyz>"
	defaultHelpURL      = "https://docs.ultrafinance.xyz"
)

// Social is one social account shown in the footer: its name, its link and its icons for light and dark mode.
type Social struct {
	Name     string
	URL      string
	Icon     string
	IconDark string
}

// NewSocial builds a footer social account whose icons are social-<name>.png and social-<name>-dark.png under the asset address.
func NewSocial(assetURL, name, link string) Social {
	icon := strings.TrimRight(strings.TrimSpace(assetURL), "/") + "/social-" + strings.ToLower(name)
	return Social{Name: name, URL: link, Icon: icon + ".png", IconDark: icon + "-dark.png"}
}

// FooterLink is one named link in the footer, such as Help.
type FooterLink struct {
	Name string
	URL  string
}

// Config holds the brand name, addresses, senders, reply address, footer details, socials and any Specs the service adds or replaces.
type Config struct {
	Brand          string
	AppURL         string
	AssetURL       string
	From           string
	SecurityFrom   string
	ReplyTo        string
	HelpURL        string
	SecurityURL    string
	PrivacyURL     string
	CompanyName    string
	CompanyAddress string
	Socials        []Social
	Specs          map[string]Spec
}

// DefaultConfig returns the UltraFinance brand settings used when nothing is configured.
func DefaultConfig() Config {
	return Config{}.withDefaults()
}

// withDefaults returns a tidied copy with empty settings filled in and trailing slashes removed from the base addresses.
func (c Config) withDefaults() Config {
	c.Brand = cmp.Or(singleLine(c.Brand), defaultBrand)
	c.AppURL = strings.TrimRight(cmp.Or(strings.TrimSpace(c.AppURL), defaultAppURL), "/")
	c.AssetURL = strings.TrimRight(cmp.Or(strings.TrimSpace(c.AssetURL), defaultAssetURL), "/")
	c.From = cmp.Or(strings.TrimSpace(c.From), defaultFrom)
	c.SecurityFrom = cmp.Or(strings.TrimSpace(c.SecurityFrom), defaultSecurityFrom)
	c.ReplyTo = strings.TrimSpace(c.ReplyTo)
	c.HelpURL = cmp.Or(strings.TrimSpace(c.HelpURL), defaultHelpURL)
	c.SecurityURL = strings.TrimSpace(c.SecurityURL)
	c.PrivacyURL = strings.TrimSpace(c.PrivacyURL)
	c.CompanyName = singleLine(c.CompanyName)
	c.CompanyAddress = singleLine(c.CompanyAddress)
	return c
}

// FooterLinks lists the Help, Security and Privacy links in that order, leaving out any whose address is empty.
func (c Config) FooterLinks() []FooterLink {
	links := make([]FooterLink, 0, 3)
	for _, link := range []FooterLink{{Name: "Help", URL: c.HelpURL}, {Name: "Security", URL: c.SecurityURL}, {Name: "Privacy", URL: c.PrivacyURL}} {
		if link.URL != "" {
			links = append(links, link)
		}
	}
	return links
}

// labelled is one setting and the name it goes by in an error.
type labelled struct {
	name  string
	value string
}

// validate checks that every address that is set is a full web link and every sender is a real email address.
func (c Config) validate() error {
	links := []labelled{
		{"app url", c.AppURL},
		{"asset url", c.AssetURL},
	}
	for _, link := range c.FooterLinks() {
		links = append(links, labelled{strings.ToLower(link.Name) + " url", link.URL})
	}
	var errs []error
	for _, social := range c.Socials {
		if singleLine(social.Name) == "" {
			errs = append(errs, errors.New("social name is required"))
		}
		links = append(links,
			labelled{"social " + social.Name + " url", social.URL},
			labelled{"social " + social.Name + " icon", social.Icon},
			labelled{"social " + social.Name + " dark icon", social.IconDark},
		)
	}
	for _, link := range links {
		if !isWebLink(link.value) {
			errs = append(errs, fmt.Errorf("%s must be a full http or https link", link.name))
		}
	}
	senders := []labelled{{"from", c.From}, {"security from", c.SecurityFrom}}
	if c.ReplyTo != "" {
		senders = append(senders, labelled{"reply-to", c.ReplyTo})
	}
	for _, sender := range senders {
		if _, err := mail.ParseAddress(sender.value); err != nil {
			errs = append(errs, fmt.Errorf("%s must be an email address, optionally with a name", sender.name))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("email: invalid config: %w", err)
	}
	return nil
}

// Turns a named Spec and its data into a finished email. Data values are cleaned to one line of plain text,
// each Spec string is filled once with them, bold marks are read from the Spec only, and the result is poured
// into the one HTML layout (which escapes everything) and its plain-text twin, both built into the kit.

package email

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"net/url"
	"strings"
	texttemplate "text/template"
	"time"
	"unicode"
)

// These are the date format every email uses, the mark for bold text in a Spec and the built-in layout files.
const (
	timeLayout     = "2 Jan 2006, 15:04 MST"
	boldMark       = "**"
	htmlLayoutFile = "templates/layout.html.tmpl"
	textLayoutFile = "templates/layout.txt.tmpl"
)

//go:embed templates
var templateFiles embed.FS

// These are the one HTML page and the one plain-text page every email is poured into.
var (
	htmlLayout = htmltemplate.Must(htmltemplate.ParseFS(templateFiles, htmlLayoutFile))
	textLayout = texttemplate.Must(texttemplate.New("layout.txt.tmpl").Funcs(texttemplate.FuncMap{"plain": plain}).ParseFS(templateFiles, textLayoutFile))
)

// Rendered is a finished email: the sender it goes out from, its subject and its HTML and plain-text bodies.
type Rendered struct {
	From    string
	Subject string
	HTML    string
	Text    string
}

// span is a run of paragraph text that is either plain or bold.
type span struct {
	Text string
	Bold bool
}

// message is a Spec with every variable filled in, ready for the layouts.
type message struct {
	Subject   string
	Preheader string
	Heading   string
	Body      [][]span
	Code      string
	Facts     []Fact
	CTA       string
	URL       string
	ShowURL   bool
	Note      string
	Reason    string
}

// layoutData is what the layouts see: the brand settings as C and the filled email as M.
type layoutData struct {
	C Config
	M message
}

// filler fills Spec strings with one email's variables and remembers anything that went wrong.
type filler struct {
	vars map[string]string
	errs []error
}

// FormatTime writes a time in the one date format used in every email.
func FormatTime(t time.Time) string {
	return t.Format(timeLayout)
}

// Render checks the brand settings, fills the named Spec with data and returns the sender, subject, HTML and text.
func Render(cfg Config, name string, data map[string]any) (Rendered, error) {
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return Rendered{}, err
	}
	return render(cfg, name, data)
}

// render builds the email from already checked brand settings, refusing unknown names, missing variables and bad button links.
func render(cfg Config, name string, data map[string]any) (Rendered, error) {
	spec, ok := lookup(cfg.Specs, name)
	if !ok {
		return Rendered{}, fmt.Errorf("%w: no spec named %q", ErrInvalidMessage, name)
	}
	f := &filler{vars: variables(cfg, data)}
	if missing := f.missing(spec.Required); len(missing) > 0 {
		return Rendered{}, fmt.Errorf("%w: %s: missing required variables %s", ErrInvalidMessage, name, strings.Join(missing, ", "))
	}
	msg := f.message(spec)
	if err := errors.Join(f.errs...); err != nil {
		return Rendered{}, fmt.Errorf("email: filling %s: %w", name, err)
	}
	if msg.CTA != "" && !isWebLink(msg.URL) {
		return Rendered{}, fmt.Errorf("%w: %s: button link must be a full http or https link", ErrInvalidMessage, name)
	}
	var html, text bytes.Buffer
	view := layoutData{C: cfg, M: msg}
	if err := errors.Join(htmlLayout.Execute(&html, view), textLayout.Execute(&text, view)); err != nil {
		return Rendered{}, fmt.Errorf("email: rendering %s: %w", name, err)
	}
	from := cfg.From
	if spec.Security {
		from = cfg.SecurityFrom
	}
	return Rendered{From: from, Subject: msg.Subject, HTML: html.String(), Text: strings.TrimSpace(text.String()) + "\n"}, nil
}

// lookup finds a Spec by its exact name, or by the part before the slash, preferring the service's own Specs over the built-in ones.
func lookup(own map[string]Spec, name string) (Spec, bool) {
	base, _, _ := strings.Cut(name, "/")
	for _, key := range []string{name, base} {
		for _, specs := range []map[string]Spec{own, Specs} {
			if spec, ok := specs[key]; ok {
				return spec, true
			}
		}
	}
	return Spec{}, false
}

// variables turns the data into one-line text values and adds Brand and AppURL, which the data cannot replace.
func variables(cfg Config, data map[string]any) map[string]string {
	vars := make(map[string]string, len(data)+2)
	for key, value := range data {
		if value != nil {
			vars[key] = singleLine(fmt.Sprint(value))
		}
	}
	vars["Brand"] = cfg.Brand
	vars["AppURL"] = cfg.AppURL
	return vars
}

// missing lists the required variables that were not passed or are empty.
func (f *filler) missing(required []string) []string {
	var missing []string
	for _, key := range required {
		if f.vars[key] == "" {
			missing = append(missing, key)
		}
	}
	return missing
}

// message fills every part of a Spec, dropping paragraphs and detail rows that end up empty.
func (f *filler) message(spec Spec) message {
	msg := message{
		Subject:   f.line(spec.Subject),
		Preheader: f.line(spec.Preheader),
		Heading:   f.line(spec.Heading),
		Code:      f.line(spec.Code),
		CTA:       f.line(spec.CTA),
		URL:       f.line(spec.URL),
		ShowURL:   spec.ShowURL,
		Note:      f.line(spec.Note),
		Reason:    f.line(spec.Reason),
	}
	for _, paragraph := range spec.Body {
		if spans := f.spans(paragraph); strings.TrimSpace(plain(spans)) != "" {
			msg.Body = append(msg.Body, spans)
		}
	}
	for _, fact := range spec.Facts {
		if value := f.line(fact.Value); value != "" {
			msg.Facts = append(msg.Facts, Fact{Label: f.line(fact.Label), Value: value, Bad: fact.Bad})
		}
	}
	return msg
}

// line fills one Spec string and trims the spaces around it.
func (f *filler) line(text string) string {
	return strings.TrimSpace(f.fill(text))
}

// spans splits a Spec paragraph into plain and bold runs first and fills each run after, so a value can never switch bold on.
func (f *filler) spans(paragraph string) []span {
	var out []span
	for i, part := range strings.Split(paragraph, boldMark) {
		if filled := f.fill(part); filled != "" {
			out = append(out, span{Text: filled, Bold: i%2 == 1})
		}
	}
	return out
}

// fill replaces the {{.Variables}} in a Spec string with their values; a variable that was not passed becomes empty.
func (f *filler) fill(text string) string {
	if !strings.Contains(text, "{{") {
		return text
	}
	tmpl, err := texttemplate.New("spec").Option("missingkey=zero").Parse(text)
	if err != nil {
		f.errs = append(f.errs, err)
		return ""
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, f.vars); err != nil {
		f.errs = append(f.errs, err)
		return ""
	}
	return out.String()
}

// plain joins the runs of a paragraph into text without any bold.
func plain(paragraph []span) string {
	var b strings.Builder
	for _, s := range paragraph {
		b.WriteString(s.Text)
	}
	return b.String()
}

// singleLine turns line breaks and other control characters into single spaces so a value cannot add lines of its own.
func singleLine(value string) string {
	spaced := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	return strings.Join(strings.Fields(spaced), " ")
}

// isWebLink reports whether a value is a full http or https link with no spaces in it.
func isWebLink(value string) bool {
	u, err := url.Parse(value)
	if err != nil || strings.ContainsFunc(value, unicode.IsSpace) {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

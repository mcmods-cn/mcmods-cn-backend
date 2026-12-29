package httpapi

import (
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mcmods-cn-backend/internal/mailer"
)

//go:embed system_mail.html
var systemMailHTML string

var systemMailTemplate = template.Must(template.New("mail").Parse(systemMailHTML))

// Select only the public name. Logos and other remote assets never enter mail.
const mailSiteNameSQL = `coalesce((select value->>'siteName' from system_settings
	where key='` + siteGeneralSettingKey + `' and jsonb_typeof(value->'siteName')='string'),'')`

func (s *Server) mailSiteName(ctx context.Context) string {
	var name string
	// Optional branding must not prevent a verification code from being sent.
	if err := s.db.QueryRow(ctx, "select "+mailSiteNameSQL).Scan(&name); err != nil {
		return ""
	}
	return name
}

type mailDetail struct{ Label, Value string }

type mailView struct {
	Locale, Site, Category, Heading  string
	Paragraphs                       []string
	Code, Expiry, Safety             string
	Details                          []mailDetail
	ActionURL, ActionLabel, LinkHint string
	Footer                           string
}

func newMailView(locale, site string, category systemText) mailView {
	locale = defaultString(normalizeMailLocale(locale), "zh-CN")
	if strings.TrimSpace(site) == "" || utf8.RuneCountInString(site) > 80 || strings.IndexFunc(site, unicode.IsControl) >= 0 {
		site = "MCMods-cn"
	}
	return mailView{Locale: locale, Site: strings.TrimSpace(site), Category: category.forLocale(locale), Footer: mailFooter.forLocale(locale)}
}

func (view mailView) message(subject string) (mailer.Message, error) {
	var html strings.Builder
	if err := systemMailTemplate.Execute(&html, view); err != nil {
		return mailer.Message{}, fmt.Errorf("render system mail: %w", err)
	}
	blocks := []string{view.Category + "\n" + view.Heading}
	blocks = append(blocks, view.Paragraphs...)
	if view.Code != "" {
		blocks = append(blocks, view.Code, view.Expiry, view.Safety)
	}
	if len(view.Details) > 0 {
		lines := make([]string, 0, len(view.Details))
		for _, detail := range view.Details {
			lines = append(lines, detail.Label+" — "+detail.Value)
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if view.ActionURL != "" {
		blocks = append(blocks, view.ActionLabel+"\n"+view.ActionURL)
	}
	blocks = append(blocks, view.Site+" · "+view.Footer)
	return mailer.Message{
		Subject:  view.Site + " · " + subject,
		TextBody: strings.Join(blocks, "\n\n"),
		HTMLBody: html.String(),
	}, nil
}

func (s *Server) sendVerificationMail(ctx context.Context, recipient, locale, purpose, code string) error {
	active, err := s.activeMailer(ctx)
	if err != nil {
		return err
	}
	msg, err := verificationEmail(locale, s.mailSiteName(ctx), purpose, code)
	if err != nil {
		return err
	}
	return active.SendMessage(ctx, recipient, msg, "")
}

func verificationEmail(locale, site, purpose, code string) (mailer.Message, error) {
	view := newMailView(locale, site, mailSecurity)
	subject, ok := verificationSubjects[purpose]
	if !ok || !verificationCodePattern.MatchString(code) {
		return mailer.Message{}, fmt.Errorf("invalid verification mail parameters")
	}
	view.Heading = verificationHeadings[purpose].forLocale(view.Locale)
	view.Paragraphs = []string{verificationInstructions[purpose].forLocale(view.Locale)}
	view.Code, view.Expiry, _ = strings.Cut(fmt.Sprintf(verificationBody.forLocale(view.Locale), code), "\n\n")
	view.Safety = verificationSafety.forLocale(view.Locale)
	return view.message(subject.forLocale(view.Locale))
}

func smtpTestEmail(locale, site, recipient string, sent time.Time) (mailer.Message, error) {
	view := newMailView(locale, site, mailTest)
	view.Heading = testMailHeading.forLocale(view.Locale)
	view.Paragraphs = []string{testMailBody.forLocale(view.Locale)}
	view.Details = []mailDetail{
		{mailSite.forLocale(view.Locale), view.Site},
		{mailRecipient.forLocale(view.Locale), recipient},
		{mailSentAt.forLocale(view.Locale), sent.UTC().Format("2006-01-02 15:04:05 UTC")},
	}
	return view.message(testMailSubject.forLocale(view.Locale))
}

func notificationEmail(locale, site, origin string, event notificationEvent) (mailer.Message, error) {
	view := newMailView(locale, site, mailNotification)
	view.Heading = defaultString(event.Title, view.Category)
	for _, line := range strings.FieldsFunc(event.Body, func(r rune) bool { return r == '\r' || r == '\n' }) {
		if line = strings.TrimSpace(line); line != "" {
			view.Paragraphs = append(view.Paragraphs, line)
		}
	}
	// Never serialize arbitrary outbox fields or internal moderation data.
	target, _ := event.Data["targetLabel"].(string)
	if target = strings.TrimSpace(target); target != "" {
		view.Details = append(view.Details, mailDetail{mailTarget.forLocale(view.Locale), target})
	}
	if status, ok := event.Data["reviewStatus"].(string); ok {
		if label, known := mailReviewStates[status]; known {
			view.Details = append(view.Details, mailDetail{mailReviewLabel.forLocale(view.Locale), label.forLocale(view.Locale)})
		}
	}
	if version := event.TemplateValues["minecraft_version"]; version != "" {
		view.Details = append(view.Details, mailDetail{"Minecraft", version})
	}
	if loader := event.TemplateValues["loader"]; loader != "" {
		view.Details = append(view.Details, mailDetail{mailLoader.forLocale(view.Locale), loader})
	}
	view.ActionURL = notificationActionURL(origin, event)
	view.ActionLabel = mailAction.forLocale(view.Locale)
	view.LinkHint = mailLinkHint.forLocale(view.Locale)
	if event.TemplateKey == "" && view.Heading != view.Category {
		// Authored announcements keep their original title and body.
		return view.message(view.Category + " · " + view.Heading)
	}
	return view.message(view.Heading)
}

// An outbox target may name a page, never a different host. A missing target
// opens the appropriate inbox. A malformed target suppresses both links.
func notificationActionURL(origin string, event notificationEvent) string {
	base, err := url.Parse(origin)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Hostname() == "" ||
		base.User != nil || (base.Path != "" && base.Path != "/") || strings.ContainsAny(origin, "?#\\") {
		return ""
	}
	target, _ := event.Data["url"].(string)
	if target == "" {
		target = "/messages"
		if event.TemplateKey == "direct_message_email" {
			target += "?tab=chats"
		} else if event.Kind != "system" && notificationKinds[event.Kind] {
			target += "?kind=" + event.Kind
		}
	}
	ref, err := url.Parse(target)
	if err != nil || ref.User != nil || ref.Opaque != "" || strings.HasPrefix(ref.Path, "//") ||
		strings.ContainsAny(target, "\\ \t\r\n") || strings.Contains(ref.Path, "\\") || strings.IndexFunc(ref.Path, unicode.IsControl) >= 0 {
		return ""
	}
	if ref.IsAbs() {
		if ref.Scheme != base.Scheme || !strings.EqualFold(ref.Host, base.Host) {
			return ""
		}
	} else if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") {
		return ""
	}
	return base.ResolveReference(ref).String()
}

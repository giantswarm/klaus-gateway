package slack

import (
	"strings"
	"unicode/utf8"
)

// externalLinkText shows a link the person is asked to open before they agree
// to: the domain it opens in bold, then the whole URL as written, in code so
// Slack neither shortens nor links it. An internationalized domain is shown
// in its punycode form, with a warning that it may imitate another one; one
// that has no punycode form is shown as written, with the same warning. The
// link must have passed muster.ValidateElicitationURL.
func externalLinkText(link string) string {
	shown, host := shownHost(link)
	var b strings.Builder
	b.WriteString(externalLinkOpensLead)
	b.WriteString("*" + escapeMrkdwn(shown) + "*")
	b.WriteString("\n`" + escapeMrkdwn(link) + "`")
	if isPunycode(shown) || !isASCII(host) {
		b.WriteString("\n")
		b.WriteString(externalLinkPunycodeWarning)
	}
	return b.String()
}

// isPunycode reports whether a host has a label in punycode, the ASCII form
// of an internationalized domain name.
func isPunycode(host string) bool {
	for label := range strings.SplitSeq(host, ".") {
		if strings.HasPrefix(strings.ToLower(label), "xn--") {
			return true
		}
	}
	return false
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf })
}

// externalLinkPromptText lays out a server's browser interaction: lead
// (mrkdwn, escaped by the caller), the server's message quoted, the whole URL,
// and tail when there is one. The message gets what room the section has
// left, so the link is never cut.
func externalLinkPromptText(lead, message, link, tail string) string {
	linkText := "\n" + externalLinkText(link)
	if tail != "" {
		tail = "\n" + tail
	}
	var b strings.Builder
	b.WriteString(lead)
	if message = strings.TrimSpace(plainMrkdwn(message)); message != "" {
		// Quoting adds "\n>" before the message and a ">" after each newline.
		room := slackSectionTextMax - utf8.RuneCountInString(lead+linkText+tail) - 2 - strings.Count(message, "\n")
		if room = min(room, elicitationMessageMaxRunes); room > 1 {
			b.WriteString("\n>")
			b.WriteString(strings.ReplaceAll(escapeMrkdwnCapped(message, room), "\n", "\n>"))
		}
	}
	b.WriteString(linkText)
	b.WriteString(tail)
	return b.String()
}

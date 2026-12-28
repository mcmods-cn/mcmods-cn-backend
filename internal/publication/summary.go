package publication

import (
	"html"
	"regexp"
	"strings"
)

var (
	summaryEmphasis = regexp.MustCompile(`(^|[[:space:]])_([^_\n]+)_([[:space:]]|$)`)
	summaryLink     = regexp.MustCompile(`!?\[([^\]]*)\](?:\((?:[^()\n]|\([^()]*\))*\)|\[[^\]]*\])`)
	summaryMarkup   = regexp.MustCompile("(?m)^[ \\t]*([#>+-]+|[0-9]+\\.)[ \\t]+|<[^>\\n]*>|[*~``]+|__|https?://[^\\s]+")
)

func MarkdownSummary(raw string) string {
	text := summaryLink.ReplaceAllString(truncateUTF8(raw, 4096), "$1")
	text = summaryEmphasis.ReplaceAllString(text, "$1$2$3")
	text = html.UnescapeString(summaryMarkup.ReplaceAllString(text, ""))
	return truncateUTF8(strings.Join(strings.Fields(text), " "), 180)
}

func truncateUTF8(value string, maximumRunes int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > maximumRunes {
		return string(runes[:maximumRunes])
	}
	return value
}

package core

import (
	"regexp"
	"strings"
)

var (
	pairedThinkRe   = regexp.MustCompile(`(?is)<(?:think|thinking)>(.*?)</(?:think|thinking)>`)
	unclosedThinkRe = regexp.MustCompile(`(?is)<(?:think|thinking)>.*$`)
	strayCloseRe    = regexp.MustCompile(`(?is)</(?:think|thinking)>`)
	multiBlankRe    = regexp.MustCompile(`\n{3,}`)
	toolErrorLineRe = regexp.MustCompile(`(?im)^[^\n]*(?:could not execute tool|not valid JSON|InputValidationError|arguments["']?\s*:\s*expected object|failed to unmarshal|invalid tool call)[^\n]*$\n?`)
)

// ExtractInnerThoughts extracts provider reasoningContent plus any paired or
// unclosed <think> / <thinking> blocks from content, returning the combined
// reasoning text and the sanitized user-facing content.
func ExtractInnerThoughts(content, reasoningContent string) (reasoning string, cleaned string) {
	var thoughts []string
	if r := strings.TrimSpace(reasoningContent); r != "" {
		thoughts = append(thoughts, r)
	}
	s := content
	if matches := pairedThinkRe.FindAllStringSubmatch(s, -1); len(matches) > 0 {
		for _, m := range matches {
			if len(m) > 1 && strings.TrimSpace(m[1]) != "" {
				thoughts = append(thoughts, strings.TrimSpace(m[1]))
			}
		}
		s = pairedThinkRe.ReplaceAllString(s, "")
	}
	if loc := unclosedThinkRe.FindStringIndex(s); loc != nil {
		tail := s[loc[0]:]
		if idx := strings.Index(tail, ">"); idx >= 0 {
			if body := strings.TrimSpace(tail[idx+1:]); body != "" {
				thoughts = append(thoughts, body)
			}
		}
		s = s[:loc[0]]
	}
	s = strayCloseRe.ReplaceAllString(s, "")
	s = multiBlankRe.ReplaceAllString(s, "\n\n")
	cleaned = strings.TrimSpace(s)
	reasoning = strings.Join(thoughts, "\n\n")
	return reasoning, cleaned
}

// SanitizeOutgoingText strips all model inner-thought / reasoning tags
// (<think>...</think>, <thinking>...</thinking>, unclosed <think>/<thinking>,
// and stray closing tags) before any text is sent or edited on Telegram.
func SanitizeOutgoingText(text string) string {
	_, cleaned := ExtractInnerThoughts(text, "")
	return StripToolErrorText(cleaned)
}

// StripToolErrorText removes internal tool-execution / argument-parse error
// lines from text that is about to be sent to a chat.
func StripToolErrorText(text string) string {
	if text == "" || !toolErrorLineRe.MatchString(text) {
		return text
	}
	out := toolErrorLineRe.ReplaceAllString(text, "")
	out = multiBlankRe.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

// IsToolErrorOnlyText reports whether text consists only of internal tool
// execution / argument validation error lines.
func IsToolErrorOnlyText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || !toolErrorLineRe.MatchString(t) {
		return false
	}
	return strings.TrimSpace(StripToolErrorText(t)) == ""
}

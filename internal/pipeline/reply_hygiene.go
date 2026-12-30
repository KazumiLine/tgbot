package pipeline

import (
	"strings"
	"unicode/utf8"
)

// openerPhrases are statements of intent that are not a result.
var openerPhrases = []string{
	"我來看一下", "我來查", "我查一下", "我看一下", "讓我看", "讓我查", "我先看", "我先查",
	"我來確認", "我確認一下", "我來檢查", "我檢查一下", "我來了解", "稍等", "等我一下", "正在查",
	"let me check", "let me look", "i'll check", "i will check", "looking into",
}

// resultMarkers suggest the reply actually reports something.
var resultMarkers = []string{"查到", "結果", "原因", "因為", "已", "沒有", "不是", "是", "發現", "結論", "建議", "目前", "完成"}

// isOpenerOnlyReply reports whether text is only an opener / statement of
// intent (e.g. 「我來看一下收工結算的程式碼，確認餘額計算邏輯。」) with no finding.
func isOpenerOnlyReply(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || utf8.RuneCountInString(t) > 80 {
		return false
	}
	if strings.Contains(t, "\n") {
		return false
	}
	lower := strings.ToLower(t)
	hasOpener := false
	for _, p := range openerPhrases {
		if strings.Contains(lower, p) {
			hasOpener = true
			break
		}
	}
	if !hasOpener {
		return false
	}
	for _, m := range resultMarkers {
		if strings.Contains(t, m) {
			return false
		}
	}
	return true
}

const openerUnfinishedText = "這件我還沒查完，目前沒有結論。要我繼續查的話跟我說一聲。"

const toolErrorUnfinishedText = "剛剛有一步沒有順利執行，這件還沒有結果。要我再試一次的話跟我說。"

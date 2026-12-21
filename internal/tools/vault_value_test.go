package tools

import "github.com/chromedp/chromedp"

func chromedpValue(sel string) chromedp.Action[string] {
	return chromedp.Value(chromedp.CSS(sel))
}

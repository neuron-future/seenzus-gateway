package xiaomi

import (
	"golang.org/x/net/html"
	"net/url"
	"strings"
)

// ProgressURL recognizes only the mailbox link emitted by Xiaomi's OAuth step.
func ProgressURL(markup string) string {
	if len(markup) > 16384 {
		return ""
	}
	tok := html.NewTokenizer(strings.NewReader(markup))
	if tok.Next() != html.StartTagToken {
		return ""
	}
	tag := tok.Token()
	if tag.Data != "a" {
		return ""
	}
	for _, a := range tag.Attr {
		if a.Key == "href" {
			u, e := url.Parse(a.Val)
			if e != nil || len(a.Val) > 8192 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
				return ""
			}
			return a.Val
		}
	}
	return ""
}

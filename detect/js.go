package detect

import (
	"bytes"
	"strings"

	"golang.org/x/net/html"
)

// jsPhrases are what pages say when they cannot work without scripts.
var jsPhrases = []string{
	"enable javascript", "javascript is required", "requires javascript",
	"javascript is disabled", "turn on javascript", "javascript must be enabled",
}

// NeedsJS reports whether a successful HTML page looks like it has to be
// rendered by a browser before it holds any content: an application shell
// (scripts and almost no text), or a page asking for JavaScript with little
// else on it.
func NeedsJS(p Page) bool {
	if p.Status < 200 || p.Status > 299 || !isHTML(p.Header) {
		return false
	}
	doc := scan(p.Body)
	text := strings.ToLower(doc.text + " " + doc.noscript)
	switch {
	case doc.scripts > 0 && len(doc.text) < 200:
		return true
	case containsAny(text, jsPhrases) && len(doc.text) < 1000:
		return true
	}
	return false
}

// scanned is a page reduced to the parts the detectors read.
type scanned struct {
	title    string
	text     string // visible text, whitespace collapsed
	noscript string // text inside <noscript>
	scripts  int
}

// scan walks the HTML tokens once. Text inside script, style, template and
// noscript elements is not visible text.
func scan(body []byte) scanned {
	var (
		out       scanned
		text      strings.Builder
		noscript  strings.Builder
		skipDepth int
		inTitle   bool
		inNoJS    bool
	)
	z := html.NewTokenizer(bytes.NewReader(body))
	for {
		switch z.Next() {
		case html.ErrorToken:
			out.text = strings.Join(strings.Fields(text.String()), " ")
			out.noscript = strings.Join(strings.Fields(noscript.String()), " ")
			out.title = strings.TrimSpace(out.title)
			return out
		case html.StartTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script":
				out.scripts++
				skipDepth++
			case "style", "template":
				skipDepth++
			case "noscript":
				inNoJS = true
			case "title":
				inTitle = true
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script", "style", "template":
				if skipDepth > 0 {
					skipDepth--
				}
			case "noscript":
				inNoJS = false
			case "title":
				inTitle = false
			}
		case html.TextToken:
			t := string(z.Text())
			switch {
			case skipDepth > 0:
			case inTitle:
				out.title += t
			case inNoJS:
				// The tokenizer hands back <noscript> content as raw text.
				noscript.WriteString(t)
				noscript.WriteByte(' ')
			default:
				text.WriteString(t)
				text.WriteByte(' ')
			}
		}
	}
}

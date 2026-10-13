// Package detect classifies a fetched page as usable, blocked, a captcha or
// challenge, or suspiciously empty.
//
// The generic detectors here look at the status code, at markers common to
// the big bot-protection vendors, and at body size. They are heuristics:
// they will miss a site's own block page, and that is what custom Detectors
// are for. A consumer chains its site-specific detectors in front of
// Default().
package detect

import (
	"bytes"
	"mime"
	"net/http"
	"strings"
)

// Outcome is the classification of one page.
type Outcome int

// The outcomes, in no particular order of severity.
const (
	OK Outcome = iota
	Blocked
	Captcha
	Empty
)

// String returns the outcome's lowercase name.
func (o Outcome) String() string {
	switch o {
	case OK:
		return "ok"
	case Blocked:
		return "blocked"
	case Captcha:
		return "captcha"
	case Empty:
		return "empty"
	default:
		return "unknown"
	}
}

// Page is what a Detector looks at.
type Page struct {
	URL    string
	Status int
	Header http.Header
	Body   []byte
}

// Detector classifies a page.
type Detector interface {
	Detect(p Page) Outcome
}

// Func adapts a function to a Detector.
type Func func(p Page) Outcome

// Detect implements Detector.
func (f Func) Detect(p Page) Outcome { return f(p) }

// Chain runs detectors in order and returns the first outcome that is not
// OK. An empty chain returns OK.
type Chain []Detector

// Detect implements Detector.
func (c Chain) Detect(p Page) Outcome {
	for _, d := range c {
		if o := d.Detect(p); o != OK {
			return o
		}
	}
	return OK
}

// Default is the generic chain: challenge markers first, so a 403 that
// carries a captcha reads as a captcha, then status codes, then a short
// body.
func Default() Detector {
	return Chain{Markers(), Status(), ShortBody(DefaultMinBody)}
}

// Status reports Blocked for 403, 429 and 999 (the code some sites use for
// "go away"). Server errors are not blocks; the retry policy handles them.
func Status() Detector {
	return Func(func(p Page) Outcome {
		switch p.Status {
		case http.StatusForbidden, http.StatusTooManyRequests, 999:
			return Blocked
		}
		return OK
	})
}

// DefaultMinBody is the body size, in bytes after trimming whitespace,
// below which ShortBody calls a successful HTML page Empty.
const DefaultMinBody = 256

// ShortBody reports Empty for a 2xx HTML (or untyped) response whose body,
// trimmed of whitespace, is shorter than min bytes. Other content types are
// left alone because a short JSON or text answer is often legitimate.
func ShortBody(minBytes int) Detector {
	return Func(func(p Page) Outcome {
		if p.Status < 200 || p.Status > 299 || !isHTML(p.Header) {
			return OK
		}
		if len(bytes.TrimSpace(p.Body)) < minBytes {
			return Empty
		}
		return OK
	})
}

// isHTML reports whether the Content-Type is HTML, or absent.
func isHTML(h http.Header) bool {
	ct := h.Get("Content-Type")
	if ct == "" {
		return true
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return mt == "text/html" || mt == "application/xhtml+xml"
}

// MarkerSet is the vocabulary Markers looks for. Every string is matched
// case-insensitively.
//
// Title phrases are decisive: a page titled "Just a moment..." is a
// challenge whatever else it holds. Body tokens are not, because the same
// scripts and widgets appear on ordinary pages (a reCAPTCHA on a login form,
// Cloudflare's bot-management script on every page it fronts); they count
// only when the page is also an error or carries little visible text.
type MarkerSet struct {
	CaptchaTitles []string
	BlockTitles   []string
	CaptchaTokens []string
	BlockTokens   []string
	// SmallPage is the visible-text length, in bytes, under which body
	// tokens are trusted on a 2xx page.
	SmallPage int
}

// DefaultMarkers covers Cloudflare, Akamai, Imperva/Incapsula, DataDome,
// PerimeterX/HUMAN, reCAPTCHA, hCaptcha and Turnstile.
func DefaultMarkers() MarkerSet {
	return MarkerSet{
		CaptchaTitles: []string{
			"just a moment", "verify you are human", "are you a robot",
			"security check", "human verification",
		},
		BlockTitles: []string{
			"attention required", "access denied", "you have been blocked",
			"pardon our interruption", "request rejected",
		},
		CaptchaTokens: []string{
			"g-recaptcha", "recaptcha/api.js", "h-captcha", "hcaptcha.com/1/api.js",
			"cf-turnstile", "challenges.cloudflare.com", "/cdn-cgi/challenge-platform",
			"captcha-delivery.com", "px-captcha", "cf-chl-",
		},
		BlockTokens: []string{
			"_incapsula_resource", "incapsula incident id", "errors.edgesuite.net",
			"reference #", "cf-error-details", "unusual traffic from your computer",
		},
		SmallPage: 2048,
	}
}

// Markers returns a detector using DefaultMarkers.
func Markers() Detector { return MarkersFrom(DefaultMarkers()) }

// MarkersFrom returns a detector that looks for the given markers.
// Captcha markers are checked before block markers.
func MarkersFrom(m MarkerSet) Detector {
	m = lowerAll(m)
	return Func(func(p Page) Outcome {
		if len(p.Body) == 0 {
			return OK
		}
		doc := scan(p.Body)
		title := strings.ToLower(doc.title)
		if containsAny(title, m.CaptchaTitles) {
			return Captcha
		}
		if containsAny(title, m.BlockTitles) {
			return Blocked
		}
		if p.Status < 400 && len(doc.text) >= m.SmallPage {
			return OK
		}
		body := strings.ToLower(string(p.Body))
		if containsAny(body, m.CaptchaTokens) {
			return Captcha
		}
		if containsAny(body, m.BlockTokens) {
			return Blocked
		}
		return OK
	})
}

func lowerAll(m MarkerSet) MarkerSet {
	low := func(in []string) []string {
		out := make([]string, len(in))
		for i, s := range in {
			out[i] = strings.ToLower(s)
		}
		return out
	}
	m.CaptchaTitles = low(m.CaptchaTitles)
	m.BlockTitles = low(m.BlockTitles)
	m.CaptchaTokens = low(m.CaptchaTokens)
	m.BlockTokens = low(m.BlockTokens)
	return m
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if n != "" && strings.Contains(s, n) {
			return true
		}
	}
	return false
}

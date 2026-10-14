package fetch

import (
	"slices"
	"strings"
)

// DefaultUserAgent is the User-Agent forage sends unless the caller sets
// another. It names forage and links to its source, so a site operator who
// sees it in a log can tell what made the request.
const DefaultUserAgent = "forage/0.2 (+https://github.com/pigfox/forage)"

// Header is one request header.
type Header struct {
	Name  string
	Value string
}

// Profile is a named set of request headers sent with every request that
// uses it. It does not imitate any browser: the default profile identifies
// forage, and a caller who wants a different User-Agent (their own crawler
// name and contact address, say) builds one with WithUserAgent.
type Profile struct {
	Name    string
	Headers []Header
}

// DefaultProfile is the profile used when none is given: forage's own
// User-Agent, plus the Accept and Accept-Encoding the client can handle.
var DefaultProfile = Profile{
	Name: "forage",
	Headers: []Header{
		{"User-Agent", DefaultUserAgent},
		{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
		{"Accept-Encoding", "gzip, deflate, br, zstd"},
	},
}

// UserAgent returns the profile's User-Agent header, or "" if it has none.
func (p Profile) UserAgent() string {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, "User-Agent") {
			return h.Value
		}
	}
	return ""
}

// WithUserAgent returns a copy of p whose User-Agent is userAgent. The
// original profile is not changed.
func (p Profile) WithUserAgent(userAgent string) Profile {
	headers := slices.DeleteFunc(slices.Clone(p.Headers), func(h Header) bool {
		return strings.EqualFold(h.Name, "User-Agent")
	})
	p.Headers = append([]Header{{"User-Agent", userAgent}}, headers...)
	return p
}

// AcceptLanguage turns a language tag into an Accept-Language value:
// "de-DE" becomes "de-DE,de;q=0.9". A value that already lists several
// languages is returned unchanged.
func AcceptLanguage(lang string) string {
	lang = strings.TrimSpace(lang)
	if lang == "" || strings.Contains(lang, ",") {
		return lang
	}
	base, _, found := strings.Cut(lang, "-")
	if !found {
		return lang
	}
	return lang + "," + base + ";q=0.9"
}

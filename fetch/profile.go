package fetch

import (
	"strings"

	utls "github.com/refraction-networking/utls"
)

// Header is one request header. Profiles hold headers as an ordered list so
// that a profile reads the way the browser it copies sends them.
type Header struct {
	Name  string
	Value string
}

// Profile pairs a TLS ClientHello fingerprint with the request headers the
// same browser sends. A request that presents Chrome's handshake with
// Firefox's headers is easier to spot than either alone, so the two travel
// together.
//
// The built-in profiles are snapshots of one browser version each; the
// User-Agent names the version whose handshake uTLS reproduces. Callers who
// need a different version build their own Profile.
type Profile struct {
	Name    string
	Hello   utls.ClientHelloID
	Headers []Header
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

// Chrome is desktop Chrome 133 on Windows.
var Chrome = Profile{
	Name:  "chrome",
	Hello: utls.HelloChrome_133,
	Headers: []Header{
		{"sec-ch-ua", `"Not(A:Brand";v="99", "Google Chrome";v="133", "Chromium";v="133"`},
		{"sec-ch-ua-mobile", "?0"},
		{"sec-ch-ua-platform", `"Windows"`},
		{"Upgrade-Insecure-Requests", "1"},
		{"User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"},
		{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"},
		{"Sec-Fetch-Site", "none"},
		{"Sec-Fetch-Mode", "navigate"},
		{"Sec-Fetch-User", "?1"},
		{"Sec-Fetch-Dest", "document"},
		{"Accept-Encoding", "gzip, deflate, br, zstd"},
		{"Accept-Language", "en-US,en;q=0.9"},
		{"Priority", "u=0, i"},
	},
}

// Firefox is desktop Firefox 120 on Windows.
var Firefox = Profile{
	Name:  "firefox",
	Hello: utls.HelloFirefox_120,
	Headers: []Header{
		{"User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:120.0) Gecko/20100101 Firefox/120.0"},
		{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"},
		{"Accept-Language", "en-US,en;q=0.5"},
		{"Accept-Encoding", "gzip, deflate, br"},
		{"Upgrade-Insecure-Requests", "1"},
		{"Sec-Fetch-Dest", "document"},
		{"Sec-Fetch-Mode", "navigate"},
		{"Sec-Fetch-Site", "none"},
		{"Sec-Fetch-User", "?1"},
	},
}

// Safari is Safari 16 on macOS.
var Safari = Profile{
	Name:  "safari",
	Hello: utls.HelloSafari_16_0,
	Headers: []Header{
		{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
		{"Sec-Fetch-Site", "none"},
		{"Accept-Encoding", "gzip, deflate, br"},
		{"Sec-Fetch-Mode", "navigate"},
		{"User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/16.0 Safari/605.1.15"},
		{"Accept-Language", "en-US,en;q=0.9"},
		{"Sec-Fetch-Dest", "document"},
	},
}

// Profiles returns the built-in profiles: Chrome, Firefox and Safari.
func Profiles() []Profile {
	return []Profile{Chrome, Firefox, Safari}
}

// ProfileByName returns the built-in profile with the given name, ignoring
// case.
func ProfileByName(name string) (Profile, bool) {
	for _, p := range Profiles() {
		if strings.EqualFold(p.Name, name) {
			return p, true
		}
	}
	return Profile{}, false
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

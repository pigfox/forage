package detect

import (
	"net/http"
	"strings"
	"testing"
)

func html200(body string) Page {
	return Page{Status: 200, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}}, Body: []byte(body)}
}

// article is a normal page with enough visible text to be trusted.
var article = "<html><head><title>Garden notes</title></head><body><p>" +
	strings.Repeat("Tomatoes need sun and water. ", 120) + "</p></body></html>"

func TestOutcomeString(t *testing.T) {
	for o, want := range map[Outcome]string{OK: "ok", Blocked: "blocked", Captcha: "captcha", Empty: "empty", Outcome(42): "unknown"} {
		if o.String() != want {
			t.Errorf("%d.String() = %q, want %q", o, o.String(), want)
		}
	}
}

func TestChainAndFunc(t *testing.T) {
	if (Chain{}).Detect(Page{}) != OK {
		t.Fatal("empty chain is not OK")
	}
	c := Chain{
		Func(func(Page) Outcome { return OK }),
		Func(func(Page) Outcome { return Captcha }),
		Func(func(Page) Outcome { return Blocked }),
	}
	if got := c.Detect(Page{}); got != Captcha {
		t.Fatalf("chain returned %v, want the first non-OK outcome", got)
	}
}

func TestStatus(t *testing.T) {
	d := Status()
	for code, want := range map[int]Outcome{200: OK, 404: OK, 500: OK, 503: OK, 403: Blocked, 429: Blocked, 999: Blocked} {
		if got := d.Detect(Page{Status: code}); got != want {
			t.Errorf("status %d: %v, want %v", code, got, want)
		}
	}
}

func TestShortBody(t *testing.T) {
	d := ShortBody(20)
	cases := []struct {
		name string
		page Page
		want Outcome
	}{
		{"short html", html200("  <p>hi</p>  "), Empty},
		{"long html", html200("<p>this is plenty of body text</p>"), OK},
		{"untyped", Page{Status: 200, Body: []byte("x")}, Empty},
		{"xhtml", Page{Status: 200, Header: http.Header{"Content-Type": {"application/xhtml+xml"}}}, Empty},
		{"json", Page{Status: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte("{}")}, OK},
		{"bad content type", Page{Status: 200, Header: http.Header{"Content-Type": {"text/html; ===="}}}, OK},
		{"not 2xx", Page{Status: 404}, OK},
		{"1xx", Page{Status: 101}, OK},
	}
	for _, tc := range cases {
		if got := d.Detect(tc.page); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMarkers(t *testing.T) {
	d := Markers()
	cases := []struct {
		name string
		page Page
		want Outcome
	}{
		{"cloudflare challenge title", html200(`<title>Just a moment...</title><body>` + strings.Repeat("x ", 3000)), Captcha},
		{"cloudflare block title", Page{Status: 403, Body: []byte(`<title>Attention Required! | Cloudflare</title>`)}, Blocked},
		{"akamai", Page{Status: 403, Body: []byte(`<title>Error</title><p>Reference #18.abc</p>`)}, Blocked},
		{"incapsula", html200(`<iframe src="/_Incapsula_Resource?x=1"></iframe>`), Blocked},
		{"datadome", Page{Status: 403, Body: []byte(`<script src="https://ct.captcha-delivery.com/c.js"></script>`)}, Captcha},
		{"turnstile on small page", html200(`<div class="cf-turnstile"></div>`), Captcha},
		{"recaptcha on a long article", html200(strings.Replace(article, "</body>", `<div class="g-recaptcha"></div></body>`, 1)), OK},
		{"cloudflare script on a long article", html200(strings.Replace(article, "</body>", `<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script></body>`, 1)), OK},
		{"plain article", html200(article), OK},
		{"small clean page", html200(`<title>Hi</title><p>hello</p>`), OK},
		{"empty body", Page{Status: 403}, OK},
	}
	for _, tc := range cases {
		if got := d.Detect(tc.page); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMarkersFromCustomSet(t *testing.T) {
	d := MarkersFrom(MarkerSet{BlockTokens: []string{"", "GO AWAY"}, SmallPage: 100})
	if got := d.Detect(html200("<p>please go away</p>")); got != Blocked {
		t.Fatalf("custom token, mixed case: %v", got)
	}
	if got := d.Detect(html200("<p>welcome</p>")); got != OK {
		t.Fatalf("empty needle matched: %v", got)
	}
}

func TestDefault(t *testing.T) {
	d := Default()
	cases := []struct {
		name string
		page Page
		want Outcome
	}{
		{"403 with a captcha is a captcha", Page{Status: 403, Body: []byte(`<div class="h-captcha"></div>`)}, Captcha},
		{"plain 429", Page{Status: 429, Body: []byte("slow down")}, Blocked},
		{"short 200", html200("<p>x</p>"), Empty},
		{"article", html200(article), OK},
	}
	for _, tc := range cases {
		if got := d.Detect(tc.page); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNeedsJS(t *testing.T) {
	cases := []struct {
		name string
		page Page
		want bool
	}{
		{"react shell", html200(`<html><body><div id="root"></div><script src="/app.js"></script></body></html>`), true},
		{"noscript plea", html200(`<html><body><noscript>You need to enable JavaScript to run this app.</noscript><p>` +
			strings.Repeat("menu ", 50) + `</p></body></html>`), true},
		{"visible plea", html200(`<p>JavaScript is required.</p>` + strings.Repeat("<p>word</p>", 30)), true},
		{"article with scripts", html200(strings.Replace(article, "</body>", `<script>track()</script><noscript>enable JavaScript</noscript></body>`, 1)), false},
		{"static small page", html200(`<p>hello there</p>`), false},
		{"json", Page{Status: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{}`)}, false},
		{"error page", Page{Status: 500, Body: []byte(`<script></script>`)}, false},
	}
	for _, tc := range cases {
		if got := NeedsJS(tc.page); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestScan(t *testing.T) {
	doc := scan([]byte(`<html><head><title> Hello  </title><style>p{}</style></head>
<body><template><p>hidden</p></template><script>var a = "<p>no</p>";</script></style>
<p>Visible   text</p><noscript>turn on scripts</noscript></body></html>`))
	if doc.title != "Hello" {
		t.Errorf("title %q", doc.title)
	}
	if doc.text != "Visible text" {
		t.Errorf("text %q", doc.text)
	}
	if doc.noscript != "turn on scripts" {
		t.Errorf("noscript %q", doc.noscript)
	}
	if doc.scripts != 1 {
		t.Errorf("scripts %d", doc.scripts)
	}
}

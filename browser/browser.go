// Package browser fetches pages with headless Chrome, for sites that build
// their content with JavaScript.
//
// *Browser implements fetch.Fetcher, so it is a drop-in alternative to the
// HTTP client: callers pass the same fetch.Request and get the same
// fetch.Response, with Body holding the rendered DOM rather than the bytes
// the server sent.
//
// One Chrome process serves every request. Each request runs in a fresh
// browser context — Chrome's equivalent of an incognito window — so cookies
// come only from the request's jar and are written back to it afterwards,
// and each request can use its own proxy.
package browser

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	cdpfetch "github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"github.com/pigfox/forage/fetch"
)

// ErrNoChrome is returned when no Chrome or Chromium binary can be found.
var ErrNoChrome = errors.New("browser: Chrome or Chromium not found")

// ErrUnsupportedRequest is returned for anything but a plain GET of an
// http or https URL.
var ErrUnsupportedRequest = errors.New("browser: only GET requests of http or https URLs are supported")

// Options configures a Browser. The zero value is usable when Chrome is on
// the PATH.
type Options struct {
	// ExecPath is the Chrome binary. Empty searches the PATH.
	ExecPath string
	// Timeout bounds one Fetch, from opening the tab to reading the DOM.
	// Default 45s.
	Timeout time.Duration
	// WaitSelector, when set, makes Fetch wait until an element matching
	// this CSS selector is visible before reading the page.
	WaitSelector string
	// Settle is an extra pause after the page loads, for content that
	// arrives late. Default none.
	Settle time.Duration
	// NoSandbox disables Chrome's sandbox, which is needed when running as
	// root inside a container.
	NoSandbox bool
	// IgnoreCertErrors accepts any TLS certificate. Use it only against
	// test servers.
	IgnoreCertErrors bool
}

// Browser is a headless Chrome behind the fetch.Fetcher interface. It is
// safe for concurrent use; each Fetch opens its own tab.
type Browser struct {
	opts Options

	allocCancel   context.CancelFunc
	browserCtx    context.Context
	browserCancel context.CancelFunc
	closeOnce     sync.Once
}

// candidates are the binary names searched for, in order.
var candidates = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"}

// lookPath is exec.LookPath; a test replaces it.
var lookPath = exec.LookPath

// FindChrome returns the path of the first Chrome or Chromium binary on the
// PATH.
func FindChrome() (string, error) {
	for _, name := range candidates {
		if p, err := lookPath(name); err == nil {
			return p, nil
		}
	}
	return "", ErrNoChrome
}

// New starts Chrome. It fails if Chrome cannot be found or does not start.
func New(opts Options) (*Browser, error) {
	if opts.ExecPath == "" {
		p, err := FindChrome()
		if err != nil {
			return nil, err
		}
		opts.ExecPath = p
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 45 * time.Second
	}

	allocOpts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(opts.ExecPath),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
	)
	if opts.NoSandbox {
		allocOpts = append(allocOpts, chromedp.NoSandbox)
	}
	if opts.IgnoreCertErrors {
		allocOpts = append(allocOpts, chromedp.IgnoreCertErrors)
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), allocOpts...)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx)
	if err := chromedp.Do(browserCtx); err != nil { // starts the browser, with no timeout
		browserCancel()
		allocCancel()
		return nil, fmt.Errorf("browser: starting %s: %w", opts.ExecPath, err)
	}
	return &Browser{
		opts:          opts,
		allocCancel:   allocCancel,
		browserCtx:    browserCtx,
		browserCancel: browserCancel,
	}, nil
}

// Close shuts Chrome down. Fetch fails after Close.
func (b *Browser) Close() error {
	b.closeOnce.Do(func() {
		b.browserCancel()
		b.allocCancel()
	})
	return nil
}

// snapshot is the rendered page, read in one evaluation.
type snapshot struct {
	URL  string `json:"url"`
	HTML string `json:"html"`
}

const snapshotJS = `({url: location.href, html: document.documentElement.outerHTML})`

// Fetch implements fetch.Fetcher. It loads req.URL in a new tab and returns
// the rendered DOM. The request's language, timezone, extra headers, cookie
// jar and proxy are applied; its Profile is not, because a Chrome engine
// presenting another browser's identity is easier to spot than one
// presenting its own. The User-Agent is Chrome's own with "Headless"
// removed.
func (b *Browser) Fetch(ctx context.Context, req fetch.Request) (*fetch.Response, error) {
	u, err := url.Parse(req.URL)
	if err != nil {
		return nil, fmt.Errorf("browser: %w", err)
	}
	if (req.Method != "" && req.Method != http.MethodGet) || req.Body != nil ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return nil, ErrUnsupportedRequest
	}

	tabCtx, cancel := chromedp.NewContext(b.browserCtx, chromedp.WithNewBrowserContext(func(p *target.CreateBrowserContextParams) {
		if req.Proxy != nil {
			p.ProxyServer = req.Proxy.Scheme + "://" + req.Proxy.Host
			p.ProxyBypassList = "<-loopback>" // send local addresses through the proxy too
		}
	}))
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	runCtx, cancelRun := context.WithTimeout(tabCtx, b.opts.Timeout)
	defer cancelRun()

	steps := []chromedp.Action[chromedp.Void]{identity(req)}
	if req.Proxy != nil && req.Proxy.User != nil {
		answerProxyAuth(runCtx, req.Proxy.User)
		steps = append(steps, call(cdpfetch.Enable, cdpfetch.EnableParams{HandleAuthRequests: new(true)}))
	}
	if len(req.Header) > 0 {
		h := network.Headers{}
		for k, v := range req.Header {
			h[k] = strings.Join(v, ", ")
		}
		steps = append(steps, call(network.SetExtraHTTPHeaders, network.SetExtraHTTPHeadersParams{Headers: h}))
	}
	if req.Jar != nil {
		if cookies := req.Jar.Cookies(u); len(cookies) > 0 {
			params := make([]*network.CookieParam, len(cookies))
			for i, c := range cookies {
				params[i] = &network.CookieParam{Name: c.Name, Value: c.Value, URL: u.String()}
			}
			steps = append(steps, call(network.SetCookies, network.SetCookiesParams{Cookies: params}))
		}
	}

	var (
		resp *network.Response
		snap snapshot
	)
	steps = append(steps, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		r, err := chromedp.NavigateResponse(u.String())(ctx, t)
		resp = r
		return err
	}))
	if b.opts.WaitSelector != "" {
		steps = append(steps, chromedp.WaitVisible(chromedp.CSS(b.opts.WaitSelector)))
	}
	if b.opts.Settle > 0 {
		steps = append(steps, chromedp.Sleep(b.opts.Settle))
	}
	steps = append(steps, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		s, err := chromedp.Evaluate[snapshot](snapshotJS)(ctx, t)
		snap = s
		return err
	}))
	if req.Jar != nil {
		steps = append(steps, saveCookies(req.Jar, &snap))
	}

	if err := chromedp.Do(runCtx, steps...); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// A canceled request reads as canceled, not as whatever
			// chromedp saw when its tab closed underneath it.
			err = ctxErr
		}
		return nil, fmt.Errorf("browser: %s: %w", req.URL, err)
	}

	out := &fetch.Response{URL: snap.URL, Header: http.Header{}, Body: []byte(snap.HTML)}
	if resp != nil {
		out.Status = int(resp.Status)
		out.Proto = resp.Protocol
		out.Header = toHeader(resp.Headers)
	}
	return out, nil
}

// call wraps one protocol command as an action.
func call[P, R any](cmd cdp.Command[P, R], params P) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, cmd, params)
		return err
	})
}

// identity sets the User-Agent (Chrome's own, minus "Headless"), the
// language and the timezone.
func identity(req fetch.Request) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		v, err := cdp.Call(ctx, t, cdpbrowser.GetVersion, cdp.Empty{})
		if err == nil {
			_, err = cdp.Call(ctx, t, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{
				UserAgent:      strings.ReplaceAll(v.UserAgent, "HeadlessChrome", "Chrome"),
				AcceptLanguage: fetch.AcceptLanguage(req.Language),
			})
		}
		if err == nil && req.Language != "" {
			locale := strings.ReplaceAll(strings.SplitN(req.Language, ",", 2)[0], "-", "_")
			_, err = cdp.Call(ctx, t, emulation.SetLocaleOverride, emulation.SetLocaleOverrideParams{Locale: locale})
		}
		if err == nil && req.Timezone != "" {
			_, err = cdp.Call(ctx, t, emulation.SetTimezoneOverride, emulation.SetTimezoneOverrideParams{TimezoneID: req.Timezone})
		}
		return err
	})
}

// answerProxyAuth lets every paused request continue and answers proxy
// authentication challenges with the proxy's credentials, until ctx ends.
func answerProxyAuth(ctx context.Context, user *url.Userinfo) {
	paused := chromedp.Events(ctx, cdpfetch.RequestPaused)
	challenges := chromedp.Events(ctx, cdpfetch.AuthRequired)
	go func() {
		for ev, err := range paused {
			if err != nil {
				return
			}
			_, _ = chromedp.Call(ctx, cdpfetch.ContinueRequest, cdpfetch.ContinueRequestParams{RequestID: ev.RequestID})
		}
	}()
	go func() {
		pass, _ := user.Password()
		for ev, err := range challenges {
			if err != nil {
				return
			}
			_, _ = chromedp.Call(ctx, cdpfetch.ContinueWithAuth, cdpfetch.ContinueWithAuthParams{
				RequestID: ev.RequestID,
				AuthChallengeResponse: &cdpfetch.AuthChallengeResponse{
					Response: cdpfetch.AuthChallengeResponseResponseProvideCredentials,
					Username: user.Username(),
					Password: pass,
				},
			})
		}
	}()
}

// saveCookies copies the tab's cookies for the final URL back into the jar.
func saveCookies(jar http.CookieJar, snap *snapshot) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		res, err := cdp.Call(ctx, t, network.GetCookies, network.GetCookiesParams{URLs: []string{snap.URL}})
		final, perr := url.Parse(snap.URL)
		if err == nil && perr == nil {
			jar.SetCookies(final, toHTTPCookies(res.Cookies))
		}
		return err
	})
}

func toHTTPCookies(in []*network.Cookie) []*http.Cookie {
	out := make([]*http.Cookie, len(in))
	for i, c := range in {
		out[i] = &http.Cookie{
			Name:     c.Name,
			Value:    c.Value,
			Path:     c.Path,
			Domain:   c.Domain,
			Secure:   c.Secure,
			HttpOnly: c.HTTPOnly,
		}
		if c.Expires > 0 {
			out[i].Expires = time.Unix(int64(c.Expires), 0)
		}
	}
	return out
}

// toHeader converts CDP's header map, where repeated headers are joined
// with newlines, to an http.Header.
func toHeader(in network.Headers) http.Header {
	h := http.Header{}
	for k, v := range in {
		for line := range strings.SplitSeq(fmt.Sprint(v), "\n") {
			h.Add(k, line)
		}
	}
	return h
}

package fetch

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/url"
	"time"
)

// transportConfig is everything a transport needs from the Client.
type transportConfig struct {
	proxy               *url.URL
	dialTimeout         time.Duration
	tlsHandshakeTimeout time.Duration
	idleConnTimeout     time.Duration
	rootCAs             *x509.CertPool
	insecureSkipVerify  bool
}

// newTransport returns a standard net/http transport: Go's own TLS stack,
// HTTP/2 when the server offers it, and the configured proxy (http, https,
// socks5 or socks5h), which net/http handles itself. The proxy is set
// explicitly, so HTTP_PROXY and similar variables are never read.
func newTransport(cfg transportConfig) *http.Transport {
	var proxy func(*http.Request) (*url.URL, error)
	if cfg.proxy != nil {
		proxy = http.ProxyURL(cfg.proxy)
	}
	return &http.Transport{
		Proxy:       proxy,
		DialContext: (&net.Dialer{Timeout: cfg.dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig: &tls.Config{
			RootCAs:            cfg.rootCAs,
			InsecureSkipVerify: cfg.insecureSkipVerify, //nolint:gosec // opt-in, for test servers only
		},
		TLSHandshakeTimeout: cfg.tlsHandshakeTimeout,
		ForceAttemptHTTP2:   true,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     cfg.idleConnTimeout,
	}
}

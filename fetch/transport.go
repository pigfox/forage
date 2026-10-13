package fetch

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/proxy"
)

// transportConfig is everything a transport needs from the Client.
type transportConfig struct {
	hello               utls.ClientHelloID
	proxy               *url.URL
	dialTimeout         time.Duration
	tlsHandshakeTimeout time.Duration
	idleConnTimeout     time.Duration
	rootCAs             *x509.CertPool
	insecureSkipVerify  bool
}

// dialer opens the connections for one transport: TCP, through the proxy
// when there is one, then a uTLS handshake so the ClientHello matches a
// real browser.
type dialer struct {
	cfg transportConfig
}

// newTransport returns an http.Transport whose HTTPS connections are made
// by uTLS. net/http reads the negotiated ALPN protocol from the
// connection's ConnectionState and speaks HTTP/2 or HTTP/1.1 accordingly,
// pooling connections as usual.
func newTransport(cfg transportConfig) *http.Transport {
	d := &dialer{cfg: cfg}
	return &http.Transport{
		Proxy:               d.plainProxy,
		DialContext:         d.dialDirect,
		DialTLSContext:      d.dialTLS,
		ForceAttemptHTTP2:   true,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     cfg.idleConnTimeout,
	}
}

// plainProxy routes plain-http requests through the configured proxy, which
// http.Transport handles itself. HTTPS requests return nil here because the
// proxy tunnel is built in dialRaw, underneath the uTLS handshake.
func (d *dialer) plainProxy(r *http.Request) (*url.URL, error) {
	if r.URL.Scheme == "http" {
		return d.cfg.proxy, nil
	}
	return nil, nil
}

// uconn is a uTLS connection that reports its state as a crypto/tls
// ConnectionState, which is what net/http looks for to learn the
// negotiated protocol.
type uconn struct {
	*utls.UConn
}

// ConnectionState implements the method net/http checks for.
func (c uconn) ConnectionState() tls.ConnectionState {
	s := c.UConn.ConnectionState()
	return tls.ConnectionState{
		Version:            s.Version,
		HandshakeComplete:  s.HandshakeComplete,
		DidResume:          s.DidResume,
		CipherSuite:        s.CipherSuite,
		NegotiatedProtocol: s.NegotiatedProtocol,
		ServerName:         s.ServerName,
		PeerCertificates:   s.PeerCertificates,
		VerifiedChains:     s.VerifiedChains,
	}
}

// dialTLS opens a connection to addr, through the proxy if one is set, and
// performs the uTLS handshake on it.
func (d *dialer) dialTLS(ctx context.Context, _, addr string) (net.Conn, error) {
	raw, err := d.dialRaw(ctx, addr)
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(addr)
	conn := utls.UClient(raw, &utls.Config{
		ServerName:         host,
		RootCAs:            d.cfg.rootCAs,
		InsecureSkipVerify: d.cfg.insecureSkipVerify, //nolint:gosec // opt-in, for test servers only
	}, d.cfg.hello)
	hctx, cancel := context.WithTimeout(ctx, d.cfg.tlsHandshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("fetch: TLS handshake with %s: %w", addr, err)
	}
	return uconn{conn}, nil
}

// dialDirect dials addr with no proxy. Plain-http requests that do use a
// proxy are sent to it by http.Transport, which calls this to reach it.
func (d *dialer) dialDirect(ctx context.Context, network, addr string) (net.Conn, error) {
	nd := &net.Dialer{Timeout: d.cfg.dialTimeout, KeepAlive: 30 * time.Second}
	return nd.DialContext(ctx, network, addr)
}

// dialRaw opens a TCP connection to addr, tunneled through the configured
// proxy when there is one.
func (d *dialer) dialRaw(ctx context.Context, addr string) (net.Conn, error) {
	p := d.cfg.proxy
	if p == nil {
		return d.dialDirect(ctx, "tcp", addr)
	}
	if p.Scheme == "http" {
		return d.dialConnect(ctx, addr)
	}
	// socks5 and socks5h; any other scheme is refused by FromURL.
	pd, err := proxy.FromURL(p, &net.Dialer{Timeout: d.cfg.dialTimeout})
	if err != nil {
		return nil, fmt.Errorf("fetch: proxy %s: %w", p.Redacted(), err)
	}
	conn, err := pd.(proxy.ContextDialer).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("fetch: proxy %s: %w", p.Redacted(), err)
	}
	return conn, nil
}

// dialConnect opens an HTTP CONNECT tunnel to addr through an HTTP proxy.
func (d *dialer) dialConnect(ctx context.Context, addr string) (net.Conn, error) {
	p := d.cfg.proxy
	conn, err := d.dialDirect(ctx, "tcp", canonicalAddr(p))
	if err != nil {
		return nil, fmt.Errorf("fetch: proxy %s: %w", p.Redacted(), err)
	}
	// net/http dials with a context that carries no deadline, so the
	// CONNECT exchange gets the dial timeout of its own.
	_ = conn.SetDeadline(time.Now().Add(d.cfg.dialTimeout))
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: http.Header{},
	}
	if p.User != nil {
		pass, _ := p.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(p.User.Username() + ":" + pass))
		req.Header.Set("Proxy-Authorization", "Basic "+cred)
	}
	br := bufio.NewReader(conn)
	var resp *http.Response
	err = req.Write(conn)
	if err == nil {
		resp, err = http.ReadResponse(br, req)
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("fetch: proxy %s: %w", p.Redacted(), err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("fetch: proxy %s refused CONNECT: %s", p.Redacted(), resp.Status)
	}
	if br.Buffered() > 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("fetch: proxy %s sent data before the TLS handshake", p.Redacted())
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// canonicalAddr returns host:port for u, filling in the scheme's default
// port.
func canonicalAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

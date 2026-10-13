package fetch

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
)

// newTLSServer starts an HTTPS test server. With h2 it offers HTTP/2
// through ALPN; without it the server speaks HTTP/1.1 only.
func newTLSServer(t *testing.T, h2 bool, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = h2
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// clientFor returns a Client that trusts srv's certificate.
func clientFor(srv *httptest.Server, opts Options) *Client {
	opts.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return New(opts)
}

// connectProxy is an HTTP proxy that supports CONNECT and plain requests.
// It records how many requests it handled and can require credentials.
type connectProxy struct {
	*httptest.Server
	hits     atomic.Int64
	wantAuth string // "Basic ..." when credentials are required
	status   int    // when non-zero, CONNECT is answered with this status
	garbage  bool   // when set, data follows the CONNECT response
}

func newConnectProxy(t *testing.T) *connectProxy {
	t.Helper()
	p := &connectProxy{}
	p.Server = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.Close)
	return p
}

func (p *connectProxy) URL() *url.URL {
	u, _ := url.Parse(p.Server.URL)
	return u
}

func (p *connectProxy) serve(w http.ResponseWriter, r *http.Request) {
	p.hits.Add(1)
	if p.wantAuth != "" && r.Header.Get("Proxy-Authorization") != p.wantAuth {
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if r.Method != http.MethodConnect {
		// Plain-http forwarding.
		out, err := http.NewRequest(r.Method, r.URL.String(), r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		out.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.Header().Set("Via", "test-proxy")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	if p.status != 0 {
		w.WriteHeader(p.status)
		return
	}
	target, err := net.Dial("tcp", r.Host)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		_ = target.Close()
		return
	}
	_, _ = buf.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
	if p.garbage {
		_, _ = buf.WriteString("unexpected")
	}
	_ = buf.Flush()
	pipe(conn, target)
}

func pipe(a, b net.Conn) {
	go func() {
		_, _ = io.Copy(a, b)
		_ = a.Close()
	}()
	go func() {
		_, _ = io.Copy(b, a)
		_ = b.Close()
	}()
}

// socks5Server is a minimal SOCKS5 server (no auth, CONNECT only) for tests.
type socks5Server struct {
	ln   net.Listener
	hits atomic.Int64
}

func newSOCKS5Server(t *testing.T) *socks5Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &socks5Server{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go s.accept()
	return s
}

func (s *socks5Server) URL() *url.URL {
	return &url.URL{Scheme: "socks5", Host: s.ln.Addr().String()}
}

func (s *socks5Server) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

func (s *socks5Server) handle(c net.Conn) {
	s.hits.Add(1)
	r := bufio.NewReader(c)
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(r, hdr); err != nil {
		_ = c.Close()
		return
	}
	methods := make([]byte, hdr[1])
	_, _ = io.ReadFull(r, methods)
	_, _ = c.Write([]byte{5, 0})
	req := make([]byte, 4)
	if _, err := io.ReadFull(r, req); err != nil {
		_ = c.Close()
		return
	}
	var host string
	switch req[3] {
	case 1:
		ip := make([]byte, 4)
		_, _ = io.ReadFull(r, ip)
		host = net.IP(ip).String()
	case 3:
		n, _ := r.ReadByte()
		name := make([]byte, n)
		_, _ = io.ReadFull(r, name)
		host = string(name)
	default:
		_ = c.Close()
		return
	}
	pb := make([]byte, 2)
	_, _ = io.ReadFull(r, pb)
	port := binary.BigEndian.Uint16(pb)
	target, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		_ = c.Close()
		return
	}
	_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	pipe(c, target)
}

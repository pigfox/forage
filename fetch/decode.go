package fetch

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// ErrBodyTooLarge is returned when a response body, before or after
// decoding, exceeds Options.MaxBodyBytes.
var ErrBodyTooLarge = errors.New("fetch: response body exceeds the size limit")

// decode undoes a Content-Encoding header. Codings are listed in the order
// they were applied, so they are removed last to first. The decoded size is
// bounded by limit so a small compressed body cannot expand without end.
func decode(body []byte, contentEncoding string, limit int64) ([]byte, error) {
	var codings []string
	for c := range strings.SplitSeq(contentEncoding, ",") {
		c = strings.ToLower(strings.TrimSpace(c))
		if c != "" && c != "identity" {
			codings = append(codings, c)
		}
	}
	for i := len(codings) - 1; i >= 0; i-- {
		r, err := decoder(codings[i], body)
		if err != nil {
			return nil, err
		}
		out, err := readLimited(r, limit)
		if closer, ok := r.(io.Closer); ok {
			_ = closer.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("fetch: decoding %s: %w", codings[i], err)
		}
		body = out
	}
	return body, nil
}

func decoder(coding string, body []byte) (io.Reader, error) {
	switch coding {
	case "gzip", "x-gzip":
		r, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("fetch: decoding gzip: %w", err)
		}
		return r, nil
	case "deflate":
		// "deflate" is zlib-wrapped by the spec, but some servers send raw
		// DEFLATE. Try zlib first and fall back.
		if r, err := zlib.NewReader(bytes.NewReader(body)); err == nil {
			return r, nil
		}
		return flate.NewReader(bytes.NewReader(body)), nil
	case "br":
		return brotli.NewReader(bytes.NewReader(body)), nil
	case "zstd":
		r, err := newZstd(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("fetch: decoding zstd: %w", err)
		}
		return r.IOReadCloser(), nil
	default:
		return nil, fmt.Errorf("fetch: unsupported content encoding %q", coding)
	}
}

// newZstd is a variable so a test can make the constructor fail; with no
// options zstd.NewReader cannot.
var newZstd = func(r io.Reader) (*zstd.Decoder, error) { return zstd.NewReader(r) }

// readLimited reads r to the end, failing with ErrBodyTooLarge once more
// than limit bytes have arrived.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, ErrBodyTooLarge
	}
	return b, nil
}

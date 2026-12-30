package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/legibet/verbatim/internal/protocol"
)

// usageTee feeds a copy of the committed body to the protocol's usage
// parser. A parser panic drops the parser and never reaches the request.
//
// A compressed body is decompressed for the parser only (docs/forwarding.md).
// The decompressors pull from a reader while the tee is pushed to, so
// a decoder goroutine runs the decompressor and hands its output back; the
// parser is only ever called from the caller's goroutine. write returns once
// the decoder asks for the next chunk, so the parser has then seen everything
// the decompressor released from the body so far, as on the plain path.
type usageTee struct {
	p protocol.UsageParser

	// Set only for a compressed body.
	in     chan []byte   // write → decoder: compressed chunks
	out    chan []byte   // decoder → write: decompressed data, nil when the chunk is used up
	done   chan struct{} // closed when the decoder has exited
	closed bool
}

// eventStream reports whether a committed body is a server-sent event
// stream: by its Content-Type, or by whether the client asked for a stream
// when the provider sent no Content-Type. An upstream may answer a stream
// request with one JSON body, as some image relays do.
func eventStream(header http.Header, requested bool) bool {
	ct := header.Get("Content-Type")
	if ct == "" {
		return requested
	}
	mt, _, _ := mime.ParseMediaType(ct)
	return mt == "text/event-stream"
}

// decoder returns how to decompress a body with the response's
// Content-Encoding. open is nil for an unencoded body; ok is false for an
// encoding verbatim cannot read, which includes a stack of several.
func decoder(header http.Header) (open func(io.Reader) (io.ReadCloser, error), ok bool) {
	switch strings.ToLower(strings.TrimSpace(strings.Join(header.Values("Content-Encoding"), ","))) {
	case "", "identity":
		return nil, true
	case "gzip", "x-gzip":
		return openGzip, true
	case "deflate":
		// HTTP "deflate" is the zlib format (RFC 9110 section 8.4.1.2).
		return zlib.NewReader, true
	case "br":
		return func(r io.Reader) (io.ReadCloser, error) { return io.NopCloser(brotli.NewReader(r)), nil }, true
	case "zstd":
		return func(r io.Reader) (io.ReadCloser, error) {
			// RFC 9659 caps the window of the zstd content coding at 8 MiB;
			// one synchronous decoder per body.
			d, err := zstd.NewReader(r, zstd.WithDecoderMaxWindow(8<<20), zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
			if err != nil {
				return nil, err
			}
			return d.IOReadCloser(), nil
		}, true
	}
	return nil, false
}

// gzipReader decodes one gzip member at a time so each member's trailing bytes
// are released during usageTee.write instead of waiting for a next-member
// header or EOF. A shared bufio.Reader preserves any bytes buffered past one
// member's trailer for concatenated multistream gzip bodies.
type gzipReader struct {
	br   *bufio.Reader
	zr   *gzip.Reader
	next bool // current member ended; Reset before reading again
}

func openGzip(r io.Reader) (io.ReadCloser, error) {
	br := bufio.NewReader(r)
	zr, err := gzip.NewReader(br)
	if err != nil {
		return nil, err
	}
	zr.Multistream(false)
	return &gzipReader{br: br, zr: zr}, nil
}

func (g *gzipReader) Read(p []byte) (int, error) {
	for {
		if g.next {
			if err := g.zr.Reset(g.br); err != nil {
				return 0, err
			}
			g.zr.Multistream(false)
			g.next = false
		}
		n, err := g.zr.Read(p)
		if errors.Is(err, io.EOF) {
			g.next = true
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (g *gzipReader) Close() error {
	return g.zr.Close()
}

// newUsageTee prepares the tee for a response with the given headers. An
// encoding decoder cannot read is not inspected: the tee gets no parser and
// usage stays null.
func newUsageTee(p protocol.UsageParser, header http.Header) *usageTee {
	t := &usageTee{p: p}
	open, ok := decoder(header)
	switch {
	case !ok:
		t.p = nil
		return t
	case open == nil:
		return t
	}
	t.in, t.out, t.done = make(chan []byte), make(chan []byte), make(chan struct{})
	go t.decode(open)
	return t
}

// decode runs the decompressor until the body ends or turns out to be
// corrupt; the parser keeps whatever it was fed before. A decompressor that
// panics on the upstream's bytes is treated as a corrupt body: this goroutine
// is not the request's, so the panic would otherwise end the process.
func (t *usageTee) decode(open func(io.Reader) (io.ReadCloser, error)) {
	defer func() {
		if v := recover(); v != nil {
			slog.Warn("usage decoder panicked; usage for this response is dropped", "panic", v)
		}
		close(t.done)
	}()
	r, err := open(&chunkReader{in: t.in, out: t.out})
	if err != nil {
		return
	}
	defer r.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			t.out <- bytes.Clone(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// chunkReader is the decompressor's input: the chunks pushed by write. When
// one is used up it tells write, which then returns, before waiting for the
// next.
type chunkReader struct {
	in    <-chan []byte
	out   chan<- []byte
	chunk []byte
	owed  bool // write is waiting for the current chunk to be used up
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.chunk) == 0 {
		if r.owed {
			r.out <- nil
			r.owed = false
		}
		c, ok := <-r.in
		if !ok {
			return 0, io.EOF
		}
		r.chunk, r.owed = c, true
	}
	n := copy(p, r.chunk)
	r.chunk = r.chunk[n:]
	return n, nil
}

// write observes one chunk of the body. b is not retained after it returns.
func (t *usageTee) write(b []byte) {
	switch {
	case t.p == nil:
	case t.in == nil:
		t.parse(b)
	default:
		select {
		case t.in <- b:
			t.receive()
		case <-t.done:
		}
	}
}

// close ends a compressed body: the decompressor sees the end of its input,
// and what it still releases is parsed. It is idempotent; call it after the
// last write and before reading the results.
func (t *usageTee) close() {
	if t.in != nil && !t.closed {
		t.closed = true
		close(t.in)
		t.receive()
	}
}

// receive parses the decoder's output until it needs the next chunk or exits.
func (t *usageTee) receive() {
	for {
		select {
		case d := <-t.out:
			if d == nil {
				return
			}
			t.parse(d)
		case <-t.done:
			return
		}
	}
}

// catch is deferred around every parser call.
func (t *usageTee) catch() {
	if v := recover(); v != nil {
		slog.Warn("usage parser panicked; usage for this response is dropped", "panic", v)
		t.p = nil
	}
}

func (t *usageTee) parse(b []byte) {
	if t.p != nil {
		defer t.catch()
		t.p.Write(b)
	}
}

func (t *usageTee) responseID() string {
	if t.p == nil {
		return ""
	}
	defer t.catch()
	return t.p.ResponseID()
}

func (t *usageTee) errorEvent() bool {
	if t.p == nil {
		return false
	}
	defer t.catch()
	return t.p.ErrorEvent()
}

func (t *usageTee) usage() (protocol.Usage, bool) {
	if t.p == nil {
		return protocol.Usage{}, false
	}
	defer t.catch()
	return t.p.Usage()
}

package proxy

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/legibet/verbatim/internal/protocol"
)

const (
	// maxDecompressedBytes caps the decompressed bytes usageTee will read from
	// a single compressed response body before dropping usage parsing.
	maxDecompressedBytes = 64 << 20

	// maxDecompressionRatio caps decompressed/compressed expansion once a
	// response has decompressed past decompressionRatioGraceBytes.
	maxDecompressionRatio = 100

	// decompressionRatioGraceBytes is the decompressed-byte floor below which
	// the expansion-ratio limit is not enforced, so small highly compressible
	// responses still parse normally.
	decompressionRatioGraceBytes = 1 << 20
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
	p        protocol.UsageParser
	stopped  bool // no more bytes should be fed to the parser or decoder
	encoding string

	// Set only for a compressed body.
	ctx          context.Context
	cancel       context.CancelFunc
	in           chan []byte   // write → decoder: compressed chunks
	out          chan []byte   // decoder → write: decompressed data, nil when the chunk is used up
	done         chan struct{} // closed when the decoder has exited
	closed       bool          // close has been called
	limitTripped atomic.Bool   // decoder hit a decompression bound; drop usage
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
		return func(r io.Reader) (io.ReadCloser, error) { return gzip.NewReader(r) }, true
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

// newUsageTee prepares the tee for a response with the given headers. An
// encoding decoder cannot read is not inspected: the tee gets no parser and
// usage stays null.
func newUsageTee(ctx context.Context, p protocol.UsageParser, header http.Header) *usageTee {
	t := &usageTee{p: p}
	open, ok := decoder(header)
	switch {
	case !ok || p == nil:
		t.p = nil
		return t
	case open == nil:
		return t
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t.encoding = strings.ToLower(strings.TrimSpace(strings.Join(header.Values("Content-Encoding"), ",")))
	t.ctx, t.cancel = context.WithCancel(ctx)
	t.in, t.out, t.done = make(chan []byte), make(chan []byte), make(chan struct{})
	go t.decode(open)
	return t
}

func decompressionLimitReason(outBytes, inBytes int64) string {
	if outBytes > maxDecompressedBytes {
		return "max_decompressed_bytes"
	}
	if outBytes > decompressionRatioGraceBytes && (outBytes-1)/maxDecompressionRatio >= inBytes {
		return "max_decompression_ratio"
	}
	return ""
}

func ctxDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	return ctx.Done()
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// decode runs the decompressor until the body ends, a decompression bound
// trips, the tee stops/cancels, or the stream turns out to be corrupt. A
// decompressor that panics on the upstream's bytes is treated as a corrupt
// body: this goroutine is not the request's, so the panic would otherwise end
// the process.
func (t *usageTee) decode(open func(io.Reader) (io.ReadCloser, error)) {
	defer func() {
		if v := recover(); v != nil {
			slog.Warn("usage decoder panicked; usage for this response is dropped", "panic", v)
		}
		close(t.done)
	}()
	cr := &chunkReader{ctx: t.ctx, in: t.in, out: t.out}
	r, err := open(cr)
	if err != nil {
		return
	}
	defer r.Close()
	buf := make([]byte, 32<<10)
	var outBytes int64
	for {
		if ctxErr(t.ctx) != nil {
			return
		}
		n, err := r.Read(buf)
		if n > 0 {
			outBytes += int64(n)
			if reason := decompressionLimitReason(outBytes, cr.read); reason != "" {
				t.limitTripped.Store(true)
				slog.Warn("usage decompression limit reached; usage for this response is dropped",
					"reason", reason, "encoding", t.encoding,
					"decompressed_bytes", outBytes, "compressed_bytes", cr.read)
				return
			}
			if ctxErr(t.ctx) != nil {
				return
			}
			select {
			case t.out <- bytes.Clone(buf[:n]):
			case <-ctxDone(t.ctx):
				return
			}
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
	ctx   context.Context
	in    <-chan []byte
	out   chan<- []byte
	chunk []byte
	owed  bool  // write is waiting for the current chunk to be used up
	read  int64 // total compressed bytes read by the decompressor
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if err := ctxErr(r.ctx); err != nil {
		return 0, err
	}
	if len(r.chunk) == 0 {
		if r.owed {
			select {
			case r.out <- nil:
				r.owed = false
			case <-ctxDone(r.ctx):
				return 0, ctxErr(r.ctx)
			}
		}
		select {
		case c, ok := <-r.in:
			if !ok {
				return 0, io.EOF
			}
			r.chunk, r.owed = c, true
		case <-ctxDone(r.ctx):
			return 0, ctxErr(r.ctx)
		}
	}
	n := copy(p, r.chunk)
	r.chunk = r.chunk[n:]
	r.read += int64(n)
	return n, nil
}

// write observes one chunk of the body. b is not retained after it returns.
func (t *usageTee) write(b []byte) {
	if len(b) == 0 || t.stopped || t.p == nil {
		return
	}
	if t.in == nil {
		if t.parse(b) {
			t.stopped = true
		}
		return
	}
	if ctxErr(t.ctx) != nil {
		t.stop()
		return
	}
	select {
	case t.in <- b:
		t.receive()
	case <-t.done:
		t.finishStopped()
	case <-ctxDone(t.ctx):
		t.stop()
	}
}

// close ends a compressed body: the decompressor sees the end of its input,
// and what it still releases is parsed. Call it once, after the last write
// and before reading the results.
func (t *usageTee) close() {
	if t.in == nil || t.closed {
		return
	}
	t.closed = true
	if t.stopped || ctxErr(t.ctx) != nil {
		t.abort()
		return
	}
	close(t.in)
	t.receive()
	if t.cancel != nil {
		t.cancel()
	}
}

// abort stops the decoder goroutine immediately without draining remaining
// compressed bytes. It is safe to call multiple times.
func (t *usageTee) abort() {
	t.stop()
	if t.limitTripped.Load() {
		t.p = nil
	}
}

// stop cancels the decoder goroutine and waits for it to exit without altering
// the parser's already-extracted state.
func (t *usageTee) stop() {
	t.stopped = true
	if t.cancel != nil {
		t.cancel()
	}
	if t.done != nil {
		<-t.done
	}
}

// finishStopped updates tee state after the decoder goroutine has exited.
func (t *usageTee) finishStopped() {
	t.stopped = true
	if t.limitTripped.Load() {
		t.p = nil
	}
	if t.cancel != nil {
		t.cancel()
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
			if t.parse(d) {
				t.stop()
				return
			}
		case <-t.done:
			t.finishStopped()
			return
		case <-ctxDone(t.ctx):
			t.abort()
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

func (t *usageTee) parse(b []byte) (done bool) {
	if t.p == nil {
		return true
	}
	defer func() {
		if t.p == nil {
			done = true
		}
	}()
	defer t.catch()
	t.p.Write(b)
	return t.p.Done()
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

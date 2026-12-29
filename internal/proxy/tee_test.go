package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/legibet/verbatim/internal/protocol"
)

func compressBytes(t *testing.T, encoding string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := compressor(t, encoding, &buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A compressed payload that expands past the 100:1 expansion-ratio ceiling
// stops decoding immediately across all four supported encodings, records null
// usage (even if an earlier event carried usage), and still forwards the raw
// compressed body to the client unchanged.
func TestUsageTeeDecompressionRatioLimit(t *testing.T) {
	// First event carries valid usage; followed by 8 MiB of repeated comment
	// bytes that compress to a few KiB (>500:1 expansion ratio, well past the
	// 1 MiB grace floor).
	prefix := []byte("data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n: ")
	zeros := bytes.Repeat([]byte("a"), 8<<20)

	for _, enc := range []string{"gzip", "deflate", "br", "zstd"} {
		t.Run(enc, func(t *testing.T) {
			var payload bytes.Buffer
			w := compressor(t, enc, &payload)
			if _, err := w.Write(prefix); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(zeros); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			compressed := payload.Bytes()

			up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Encoding", enc)
				w.Write(compressed)
			})
			g := newGateway(t, "providers:\n"+prov("a", "chat", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`, func(o *Options) { o.Pricing = testPrices(t, "m") })

			res := g.post(t, "/v1/chat/completions", `{"model":"m","stream":true}`, "Accept-Encoding", enc)
			if res.status != 200 || res.header.Get("Content-Encoding") != enc || len(res.body) != len(compressed) || res.body != string(compressed) {
				t.Fatalf("client got status=%d encoding=%q len=%d, want 200 %q len=%d",
					res.status, res.header.Get("Content-Encoding"), len(res.body), enc, len(compressed))
			}

			row := g.row(t, res.rid)
			if row.Outcome != "completed" {
				t.Errorf("outcome = %s, want completed", row.Outcome)
			}
			if row.InputTokens != nil || row.OutputTokens != nil || row.UsageJSON != nil || row.CostUSD != nil {
				t.Errorf("usage recorded after ratio limit tripped: input=%v output=%v cost=%v",
					deref(row.InputTokens), deref(row.OutputTokens), deref(row.CostUSD))
			}
		})
	}
}

// A compressed response whose expansion stays below 100:1 but exceeds the hard
// 64 MiB decompressed byte ceiling stops decoding, yields null usage, and
// forwards the complete raw response unchanged.
func TestUsageTeeDecompressionByteLimit(t *testing.T) {
	// Generate a 2 MiB incompressible base64 block and repeat it 33 times
	// (66 MiB total) with a 128 KiB zstd window so the compression ratio stays
	// ~1.3:1 (well below 100:1) while exceeding maxDecompressedBytes (64 MiB).
	raw := make([]byte, (3<<20)/2)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < len(raw); i += 8 {
		v := rng.Uint64()
		for j := range min(8, len(raw)-i) {
			raw[i+j] = byte(v >> (8 * j))
		}
	}
	block := base64.StdEncoding.EncodeToString(raw) // 2 MiB

	var payload bytes.Buffer
	zw, err := zstd.NewWriter(&payload, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithWindowSize(128<<10))
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(zw, `{"id":"big","usage":{"prompt_tokens":10,"completion_tokens":5},"b64_json":"`)
	for range 33 {
		io.WriteString(zw, block)
	}
	io.WriteString(zw, `"}`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	compressed := payload.Bytes()

	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "zstd")
		w.Write(compressed)
	})
	g := newGateway(t, "providers:\n"+prov("a", "chat", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`, func(o *Options) { o.Pricing = testPrices(t, "m") })

	res := g.post(t, "/v1/chat/completions", chatBody, "Accept-Encoding", "zstd")
	if res.status != 200 || res.header.Get("Content-Encoding") != "zstd" || len(res.body) != len(compressed) {
		t.Fatalf("client got status=%d encoding=%q len=%d, want 200 zstd len=%d",
			res.status, res.header.Get("Content-Encoding"), len(res.body), len(compressed))
	}
	row := g.row(t, res.rid)
	if row.Outcome != "completed" {
		t.Errorf("outcome = %s, want completed", row.Outcome)
	}
	if row.InputTokens != nil || row.OutputTokens != nil || row.UsageJSON != nil {
		t.Errorf("usage recorded after byte limit tripped: input=%v output=%v",
			deref(row.InputTokens), deref(row.OutputTokens))
	}
}

// Small, highly compressible responses below the 1 MiB grace floor still parse
// normally even when their compression ratio exceeds 100:1.
func TestUsageTeeDecompressionGraceFloor(t *testing.T) {
	// ~512 KiB of spaces + valid JSON compresses to < 1 KiB (>500:1 ratio),
	// well under the 1 MiB grace floor.
	body := []byte(`{"id":"small","usage":{"prompt_tokens":10,"completion_tokens":5}}` + strings.Repeat(" ", 512<<10))

	for _, enc := range []string{"gzip", "deflate", "br", "zstd"} {
		t.Run(enc, func(t *testing.T) {
			compressed := compressBytes(t, enc, body)
			if len(body)/len(compressed) <= maxDecompressionRatio {
				t.Fatalf("test fixture ratio %d:1 did not exceed %d:1", len(body)/len(compressed), maxDecompressionRatio)
			}
			up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", enc)
				w.Write(compressed)
			})
			g := newGateway(t, "providers:\n"+prov("a", "chat", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
			res := g.post(t, "/v1/chat/completions", chatBody, "Accept-Encoding", enc)
			if res.status != 200 || res.body != string(compressed) {
				t.Fatalf("got %d len=%d, want 200 len=%d", res.status, len(res.body), len(compressed))
			}
			row := g.row(t, res.rid)
			if deref(row.InputTokens) != int64(10) || deref(row.OutputTokens) != int64(5) {
				t.Errorf("input=%v output=%v, want 10/5", deref(row.InputTokens), deref(row.OutputTokens))
			}
		})
	}
}

// A non-streamed compressed response that overflows the 8 MiB bodyParser cap
// stops the decoder immediately on the overflowing chunk instead of
// decompressing to EOF.
func TestUsageTeeStopsOnBodyOverflow(t *testing.T) {
	// Build a gzip stream with ~10 MiB of non-string JSON numbers whose
	// compression ratio stays well under 100:1 (random integers).
	var raw bytes.Buffer
	raw.WriteString(`{"id":"wide","pad":[`)
	rng := rand.New(rand.NewPCG(3, 4))
	for raw.Len() < 10<<20 {
		// Mix pseudo-random digits so gzip ratio is ~3:1 (below 100:1).
		var digits [10]byte
		v := rng.Uint64()
		for i := range digits {
			digits[i] = '0' + byte((v>>uint(i*5))%10)
		}
		raw.Write(digits[:])
		raw.WriteByte(',')
	}
	raw.WriteString(`0],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)

	var gz bytes.Buffer
	zw, err := gzip.NewWriterLevel(&gz, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	compressed := gz.Bytes()

	// Feed in 32 KiB chunks directly to usageTee and verify the decoder exits
	// before all compressed chunks are fed (i.e. on the chunk that overflows 8 MiB).
	h := http.Header{"Content-Encoding": {"gzip"}}
	tee := newUsageTee(t.Context(), protocol.Lookup(protocol.Chat).NewUsageParser(protocol.Create, false), h)
	defer tee.abort()

	stoppedAt := -1
	for off := 0; off < len(compressed); off += 32 << 10 {
		end := min(off+(32<<10), len(compressed))
		tee.write(compressed[off:end])
		select {
		case <-tee.done:
			if stoppedAt == -1 {
				stoppedAt = end
			}
		default:
		}
	}
	tee.close()

	if stoppedAt == -1 || stoppedAt >= len(compressed) {
		t.Fatalf("decoder stopped at %d / %d compressed bytes; want early stop on overflow chunk", stoppedAt, len(compressed))
	}
	if u, ok := tee.usage(); ok {
		t.Errorf("usage = %+v, want none after body overflow", u)
	}
	if tee.limitTripped.Load() {
		t.Error("decompression limit tripped; expected parser overflow stop signal")
	}
}

// A compressed SSE stream stops decoding as soon as [DONE] is observed while
// preserving the usage and response ID extracted before [DONE].
func TestUsageTeeStopsOnStreamDone(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	io.WriteString(zw, "data: {\"id\":\"c_done\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
	zw.Flush()
	firstPartLen := gz.Len()
	// Append trailing data that should never be decoded or parsed.
	io.WriteString(zw, "data: {\"id\":\"c_late\",\"choices\":[],\"usage\":{\"prompt_tokens\":99,\"completion_tokens\":99}}\n\n")
	zw.Close()
	compressed := gz.Bytes()

	h := http.Header{"Content-Encoding": {"gzip"}}
	tee := newUsageTee(t.Context(), protocol.Lookup(protocol.Chat).NewUsageParser(protocol.Create, true), h)
	defer tee.abort()

	tee.write(compressed[:firstPartLen])
	select {
	case <-tee.done:
	case <-time.After(time.Second):
		t.Fatal("decoder did not exit immediately after [DONE]")
	}
	tee.write(compressed[firstPartLen:])
	tee.close()

	u, ok := tee.usage()
	if !ok || deref(u.Input) != int64(7) || deref(u.Output) != int64(3) {
		t.Errorf("usage = %+v (ok=%v), want 7/3", u, ok)
	}
	if got := tee.responseID(); got != "c_done" {
		t.Errorf("responseID = %q, want c_done", got)
	}
}

// A client disconnect during a compressed response exits the decoder goroutine
// promptly without draining remaining compressed data or leaking goroutines.
func TestUsageTeeCancelAndIdleTimeout(t *testing.T) {
	t.Run("unit cancel exits without draining", func(t *testing.T) {
		// Create a gzip payload that expands to several megabytes.
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		io.WriteString(zw, "data: {\"id\":\"c1\",\"choices\":[]}\n\n")
		zw.Flush()
		firstChunk := bytes.Clone(gz.Bytes())
		io.WriteString(zw, strings.Repeat("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n", 50000))
		zw.Close()

		ctx, cancel := context.WithCancel(t.Context())
		h := http.Header{"Content-Encoding": {"gzip"}}
		tee := newUsageTee(ctx, protocol.Lookup(protocol.Chat).NewUsageParser(protocol.Create, true), h)
		tee.write(firstChunk)

		cancel()
		select {
		case <-tee.done:
		case <-time.After(time.Second):
			t.Fatal("decoder goroutine did not exit promptly on context cancellation")
		}
		// Subsequent writes and close are no-ops and do not hang.
		tee.write(gz.Bytes()[len(firstChunk):])
		tee.close()
	})

	t.Run("client disconnect mid-compressed-stream", func(t *testing.T) {
		firstSent := make(chan struct{})
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			io.WriteString(zw, "data: {\"id\":\"c1\",\"choices\":[]}\n\n")
			zw.Flush()
			w.(http.Flusher).Flush()
			close(firstSent)
			<-r.Context().Done()
			zw.Close()
		})
		g := newGateway(t, "providers:\n"+prov("a", "chat", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "POST", g.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		rid := resp.Header.Get("X-Verbatim-Request-Id")
		<-firstSent
		cancel()
		resp.Body.Close()

		if !g.h.Wait(5 * time.Second) {
			t.Fatal("handler did not finish promptly after client disconnect")
		}
		if row := g.row(t, rid); row.Outcome != "client_cancelled" {
			t.Errorf("outcome = %s, want client_cancelled", row.Outcome)
		}
	})

	t.Run("idle timeout mid-compressed-stream", func(t *testing.T) {
		stall := make(chan struct{})
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			io.WriteString(zw, "data: {\"id\":\"c1\",\"choices\":[]}\n\n")
			zw.Flush()
			w.(http.Flusher).Flush()
			select {
			case <-stall:
			case <-r.Context().Done():
			}
		})
		t.Cleanup(func() { close(stall) })
		g := newGateway(t, "server:\n  idle_timeout: 100ms\nproviders:\n"+prov("a", "chat", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
		res := g.post(t, "/v1/chat/completions", `{"model":"m","stream":true}`, "Accept-Encoding", "gzip")
		if res.status != 200 || !errors.Is(res.err, io.ErrUnexpectedEOF) {
			t.Fatalf("got status=%d err=%v, want 200 + ErrUnexpectedEOF", res.status, res.err)
		}
		if row := g.row(t, res.rid); row.Outcome != "truncated" {
			t.Errorf("outcome = %s, want truncated", row.Outcome)
		}
	})
}

// Large legitimate compressed b64_json image responses stay within decompression
// limits, elide the long base64 string, and still log accurate usage.
func TestCompressedLargeImageUsage(t *testing.T) {
	// ~2 MiB of high-entropy base64 data (past the 1 MiB ratio grace floor and
	// 4 KiB string elision limit, with realistic PNG/JPEG compression ratio).
	raw := make([]byte, (3<<20)/2)
	rng := rand.New(rand.NewPCG(7, 8))
	for i := 0; i < len(raw); i += 8 {
		v := rng.Uint64()
		for j := range min(8, len(raw)-i) {
			raw[i+j] = byte(v >> (8 * j))
		}
	}
	body := []byte(`{"created":1,"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(raw) + `"}],"usage":{"input_tokens":12,"output_tokens":515}}`)

	for _, enc := range []string{"gzip", "deflate", "br", "zstd"} {
		t.Run(enc, func(t *testing.T) {
			compressed := compressBytes(t, enc, body)
			up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", enc)
				w.Write(compressed)
			})
			g := newGateway(t, "providers:\n"+prov("img", "images", up.URL+"/v1")+`
routes:
  - model: gpt-image-2
    targets: [{provider: img}]
`)
			res := g.post(t, "/v1/images/generations", `{"model":"gpt-image-2","prompt":"a red circle"}`, "Accept-Encoding", enc)
			if res.status != 200 || res.header.Get("Content-Encoding") != enc || len(res.body) != len(compressed) {
				t.Fatalf("got status=%d enc=%q len=%d, want 200 %q len=%d",
					res.status, res.header.Get("Content-Encoding"), len(res.body), enc, len(compressed))
			}
			row := g.row(t, res.rid)
			if row.Outcome != "completed" || deref(row.InputTokens) != int64(12) || deref(row.OutputTokens) != int64(515) {
				t.Errorf("row: outcome=%s input=%v output=%v, want completed 12/515",
					row.Outcome, deref(row.InputTokens), deref(row.OutputTokens))
			}
		})
	}
}

package helps

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// claudeGzipMinBytes matches the threshold Claude Code uses for its own gzip request bodies.
const claudeGzipMinBytes = 4096

var claudeGzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

type compositeReadCloser struct {
	io.Reader
	closers []func() error
}

func (c *compositeReadCloser) Close() error {
	var firstErr error
	for i := range c.closers {
		if c.closers[i] == nil {
			continue
		}
		if err := c.closers[i](); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// peekableBody wraps a bufio.Reader around the original ReadCloser so that
// magic bytes can be inspected without consuming them from the stream.
type peekableBody struct {
	*bufio.Reader
	closer io.Closer
}

func (p *peekableBody) Close() error {
	return p.closer.Close()
}

// DecodeResponseBody decodes a compressed HTTP response body using header-declared
// Content-Encoding values or magic-byte fallback.
func DecodeResponseBody(body io.ReadCloser, header http.Header) (io.ReadCloser, error) {
	var encoding string
	if header != nil {
		encoding = strings.Join(header.Values("Content-Encoding"), ",")
	}
	return DecodeResponseBodyWithEncoding(body, encoding)
}

// DecodeResponseBodyWithEncoding decodes a compressed HTTP response body using the
// provided Content-Encoding header value or magic-byte fallback when empty.
func DecodeResponseBodyWithEncoding(body io.ReadCloser, contentEncoding string) (io.ReadCloser, error) {
	if body == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	if contentEncoding == "" {
		// No Content-Encoding header. Attempt best-effort magic-byte detection to
		// handle misbehaving upstreams that compress without setting the header.
		pb := &peekableBody{Reader: bufio.NewReader(body), closer: body}
		magic, peekErr := pb.Peek(4)
		if peekErr == nil || (peekErr == io.EOF && len(magic) >= 2) {
			switch {
			case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
				gzipReader, gzErr := gzip.NewReader(pb)
				if gzErr != nil {
					_ = pb.Close()
					return nil, fmt.Errorf("magic-byte gzip: failed to create reader: %w", gzErr)
				}
				return &compositeReadCloser{
					Reader: gzipReader,
					closers: []func() error{
						gzipReader.Close,
						pb.Close,
					},
				}, nil
			case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
				decoder, zdErr := zstd.NewReader(pb)
				if zdErr != nil {
					_ = pb.Close()
					return nil, fmt.Errorf("magic-byte zstd: failed to create reader: %w", zdErr)
				}
				return &compositeReadCloser{
					Reader: decoder,
					closers: []func() error{
						func() error { decoder.Close(); return nil },
						pb.Close,
					},
				}, nil
			}
		}
		return pb, nil
	}
	encodings := strings.Split(contentEncoding, ",")
	reader := io.Reader(body)
	decoderClosers := make([]func() error, 0, len(encodings))
	cleanup := func() {
		for i := len(decoderClosers) - 1; i >= 0; i-- {
			_ = decoderClosers[i]()
		}
		_ = body.Close()
	}
	for index := len(encodings) - 1; index >= 0; index-- {
		encoding := strings.TrimSpace(strings.ToLower(encodings[index]))
		switch encoding {
		case "", "identity":
			continue
		case "gzip":
			gzipReader, errGzip := gzip.NewReader(reader)
			if errGzip != nil {
				cleanup()
				return nil, fmt.Errorf("failed to create gzip reader: %w", errGzip)
			}
			reader = gzipReader
			decoderClosers = append(decoderClosers, gzipReader.Close)
		case "deflate":
			deflateReader, errDeflate := newDeflateReader(reader)
			if errDeflate != nil {
				cleanup()
				return nil, errDeflate
			}
			reader = deflateReader
			decoderClosers = append(decoderClosers, deflateReader.Close)
		case "br":
			reader = brotli.NewReader(reader)
		case "zstd":
			decoder, errZstd := zstd.NewReader(reader)
			if errZstd != nil {
				cleanup()
				return nil, fmt.Errorf("failed to create zstd reader: %w", errZstd)
			}
			reader = decoder
			decoderClosers = append(decoderClosers, func() error {
				decoder.Close()
				return nil
			})
		default:
			cleanup()
			return nil, fmt.Errorf("unsupported content encoding %q", encoding)
		}
	}
	if len(decoderClosers) == 0 && reader == body {
		return body, nil
	}
	closers := make([]func() error, 0, len(decoderClosers)+1)
	for index := len(decoderClosers) - 1; index >= 0; index-- {
		closers = append(closers, decoderClosers[index])
	}
	closers = append(closers, body.Close)
	return &compositeReadCloser{Reader: reader, closers: closers}, nil
}

func newDeflateReader(reader io.Reader) (io.ReadCloser, error) {
	buffered := bufio.NewReader(reader)
	header, errPeek := buffered.Peek(2)
	if errPeek == nil && isZlibHeaderBytes(header) {
		zlibReader, errZlib := zlib.NewReader(buffered)
		if errZlib != nil {
			return nil, fmt.Errorf("failed to create zlib deflate reader: %w", errZlib)
		}
		return zlibReader, nil
	}
	return flate.NewReader(buffered), nil
}

func isZlibHeaderBytes(header []byte) bool {
	if len(header) < 2 {
		return false
	}
	cmf, flg := header[0], header[1]
	return cmf&0x0f == 8 && cmf>>4 <= 7 && (uint16(cmf)<<8|uint16(flg))%31 == 0
}

func hasContentEncodingHeader(h http.Header) bool {
	for key, values := range h {
		if !strings.EqualFold(key, "Content-Encoding") {
			continue
		}
		for _, v := range values {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// CompressClaudeRequest returns a gzip-compressed clone of req, or nil when
// compression is disabled, not eligible, or does not shrink the payload.
// Anthropic accepts only gzip; it answers zstd with 400 and br with 415.
func CompressClaudeRequest(req *http.Request, body []byte, cfg *config.Config) *http.Request {
	if req == nil || cfg == nil || !cfg.Claude.UpstreamRequestCompression ||
		!IsAnthropicUpstreamURL(req.URL) || len(body) < claudeGzipMinBytes ||
		hasContentEncodingHeader(req.Header) {
		return nil
	}
	var compressed bytes.Buffer
	writer, _ := claudeGzipWriterPool.Get().(*gzip.Writer)
	if writer == nil {
		writer = gzip.NewWriter(&compressed)
	} else {
		writer.Reset(&compressed)
	}
	_, errWrite := writer.Write(body)
	errClose := writer.Close()
	writer.Reset(io.Discard)
	if errWrite != nil || errClose != nil {
		return nil
	}
	claudeGzipWriterPool.Put(writer)
	compressedBytes := compressed.Bytes()
	if len(compressedBytes) >= len(body) {
		return nil
	}
	compressedReq := req.Clone(req.Context())
	if compressedReq.Header == nil {
		compressedReq.Header = make(http.Header)
	}
	compressedReq.ContentLength = int64(len(compressedBytes))
	compressedReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(compressedBytes)), nil
	}
	compressedReq.Body, _ = compressedReq.GetBody()
	compressedReq.Header.Set("Content-Encoding", "gzip")
	return compressedReq
}

// errReader replays a read error after the bytes buffered before it.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// firstByteCaptureReader records the timestamp of the first non-empty Read.
type firstByteCaptureReader struct {
	r           io.Reader
	now         func() time.Time
	firstByteAt *time.Time
}

func (r *firstByteCaptureReader) Read(p []byte) (int, error) {
	n, errRead := r.r.Read(p)
	if n > 0 && r.firstByteAt != nil && r.firstByteAt.IsZero() {
		*r.firstByteAt = r.now()
	}
	return n, errRead
}

func isEncodingIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '/'
}

func isQuoteByte(b byte) bool {
	return b == '\'' || b == '"' || b == '`'
}

func hasStandaloneToken(msg, token string) bool {
	offset := 0
	for {
		idx := strings.Index(msg[offset:], token)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(token)
		leftOK := start == 0 || (!isEncodingIdentByte(msg[start-1]) && msg[start-1] != '.')
		rightOK := end == len(msg) || (!isEncodingIdentByte(msg[end]) && !(msg[end] == '.' && end+1 < len(msg) && isEncodingIdentByte(msg[end+1])))
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func hasHeaderContextAround(msg string, start, end int) bool {
	before := strings.TrimRight(msg[:start], " \t'\":")
	after := strings.TrimLeft(msg[end:], " \t'\":")
	return strings.HasSuffix(before, "header") || strings.HasPrefix(after, "header")
}

func precededByNonHeaderNoun(prefix string) bool {
	trimmed := strings.TrimRight(prefix, " \t'\":([")
	for _, noun := range []string{
		"parameter", "param", "property", "field", "argument", "arg",
		"attribute", "key", "column", "tool", "tools", "schema", "input", "name",
	} {
		if strings.HasSuffix(trimmed, noun) {
			nounStart := len(trimmed) - len(noun)
			if nounStart == 0 || !isEncodingIdentByte(trimmed[nounStart-1]) {
				return true
			}
		}
	}
	return false
}

// containsContentEncodingHeaderMention reports whether msg references the HTTP
// Content-Encoding header itself rather than a tool parameter, schema property,
// or dotted path segment.
func containsContentEncodingHeaderMention(msg string) bool {
	for _, needle := range []string{"content-encoding", "content encoding"} {
		offset := 0
		for {
			idx := strings.Index(msg[offset:], needle)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(needle)
			leftOK := start == 0 || (!isEncodingIdentByte(msg[start-1]) && msg[start-1] != '.')
			rightOK := end == len(msg) || (!isEncodingIdentByte(msg[end]) && !(msg[end] == '.' && end+1 < len(msg) && isEncodingIdentByte(msg[end+1])))
			if leftOK && rightOK {
				quoted := (start > 0 && isQuoteByte(msg[start-1])) || (end < len(msg) && isQuoteByte(msg[end]))
				if !precededByNonHeaderNoun(msg[:start]) && (!quoted || hasHeaderContextAround(msg, start, end)) {
					return true
				}
			}
			offset = start + 1
		}
	}
	return false
}

func isClaudeEncodingRejectionMessage(msg string) bool {
	for _, code := range []string{
		"request_body_encoding_unsupported",
		"request_body_encoding_invalid",
		"request_body_encoding_malformed",
	} {
		if hasStandaloneToken(msg, code) {
			return true
		}
	}
	if !containsContentEncodingHeaderMention(msg) {
		return false
	}
	for _, phrase := range []string{
		"unsupported content-encoding",
		"unsupported content encoding",
		"invalid content-encoding",
		"invalid content encoding",
		"unknown content-encoding",
		"unknown content encoding",
		"bad content-encoding",
		"bad content encoding",
		"malformed content-encoding",
		"malformed content encoding",
		"unrecognized content-encoding",
		"unrecognized content encoding",
		"disallowed content-encoding",
		"disallowed content encoding",
		"unsupported",
		"not supported",
		"not accepted",
		"not allowed",
		"unrecognized",
		"unknown encoding",
		"invalid encoding",
		"invalid header",
		"failed to decode",
		"failed to decompress",
		"cannot decode",
		"cannot decompress",
		"decompression",
		"corrupt",
		"malformed",
		"rejected",
	} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

func isClaudeEncodingRejectionBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if gjson.ValidBytes(trimmed) {
		errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "error.type").String()))
		errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "error.code").String()))
		errMsg := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "error.message").String()))
		if errType == "" {
			topType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "type").String()))
			if topType != "error" {
				errType = topType
			}
		}
		if errCode == "" {
			errCode = strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "code").String()))
		}
		if errMsg == "" {
			errMsg = strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "message").String()))
		}
		if strings.HasPrefix(errType, "request_body_encoding_") || strings.HasPrefix(errCode, "request_body_encoding_") {
			return true
		}
		if errMsg == "" {
			return false
		}
		return isClaudeEncodingRejectionMessage(errMsg)
	}
	return isClaudeEncodingRejectionMessage(strings.ToLower(string(trimmed)))
}

// ClaudeRejectedRequestEncoding reports whether resp rejects the request body encoding.
// A 400 qualifies only when its structured error type/code or error message rejects the
// request encoding, so ordinary invalid requests are not uploaded twice; resp.Body stays
// readable for the caller and preserves first-byte TTFT on non-retried 400 responses.
func ClaudeRejectedRequestEncoding(resp *http.Response) bool {
	return claudeRejectedRequestEncoding(resp, time.Now)
}

func claudeRejectedRequestEncoding(resp *http.Response, now func() time.Time) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	if resp.StatusCode != http.StatusBadRequest || resp.Body == nil {
		return false
	}
	if now == nil {
		now = time.Now
	}
	// Read beneath the usage tracker so this probe does not commit TTFT for a
	// response the retry may discard, while still capturing the true first-byte
	// timestamp to commit if the response is kept.
	body := &resp.Body
	var tracked *usageTTFTReadCloser
	if tBody, ok := resp.Body.(*usageTTFTReadCloser); ok && tBody != nil {
		tracked = tBody
		body = &tBody.ReadCloser
	}
	if *body == nil {
		return false
	}
	var firstByteAt time.Time
	raw, errRead := io.ReadAll(&firstByteCaptureReader{
		r:           *body,
		now:         now,
		firstByteAt: &firstByteAt,
	})
	if errClose := (*body).Close(); errClose != nil {
		log.Errorf("claude request gzip: close rejection body error: %v", errClose)
	}
	if errRead != nil {
		*body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), errReader{errRead}))
		tracked.commitAt(firstByteAt)
		return false
	}
	*body = io.NopCloser(bytes.NewReader(raw))
	decoded, errDecode := DecodeResponseBody(io.NopCloser(bytes.NewReader(raw)), resp.Header)
	if errDecode != nil {
		tracked.commitAt(firstByteAt)
		return false
	}
	defer func() {
		if errClose := decoded.Close(); errClose != nil {
			log.Errorf("claude request gzip: close decoded rejection body error: %v", errClose)
		}
	}()
	message, errDecodedRead := io.ReadAll(decoded)
	if errDecodedRead != nil {
		tracked.commitAt(firstByteAt)
		return false
	}
	if isClaudeEncodingRejectionBody(message) {
		return true
	}
	tracked.commitAt(firstByteAt)
	return false
}

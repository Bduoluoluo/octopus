package helper

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
)

// SetSSERequestHeaders prevents implicit gzip negotiation. Some upstreams
// flush their HTTP writer on each event but leave the compressor buffered.
func SetSSERequestHeaders(header http.Header) {
	header.Set("Accept", "text/event-stream")
	header.Set("Accept-Encoding", "identity")
}

// DecodeSSEGzip handles providers that always compress and channels that
// explicitly request gzip. Go only auto-decodes gzip it negotiated itself.
func DecodeSSEGzip(response *http.Response) {
	if response.Uncompressed || !strings.EqualFold(strings.TrimSpace(response.Header.Get("Content-Encoding")), "gzip") {
		return
	}
	response.Body = &gzipStream{ReadCloser: response.Body}
	response.Header.Del("Content-Encoding")
	response.Header.Del("Content-Length")
	response.ContentLength = -1
	response.Uncompressed = true
}

// Read the gzip header on the stream reader goroutine so that a stalled
// provider cannot block heartbeats. Close interrupts the underlying read.
type gzipStream struct {
	io.ReadCloser
	reader *gzip.Reader
	err    error
}

func (s *gzipStream) Read(p []byte) (int, error) {
	if s.reader == nil && s.err == nil {
		s.reader, s.err = gzip.NewReader(s.ReadCloser)
	}
	if s.err != nil {
		return 0, s.err
	}
	return s.reader.Read(p)
}

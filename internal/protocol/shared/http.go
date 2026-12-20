package shared

import (
	"bytes"
	"context"
	"io"
	"net/http"
)

// BufferedBody wraps immutable JSON bytes. Each reader has its own cursor,
// so transport, retry and accounting can share the payload.
type bufferedBody struct{ *bytes.Buffer }

func (bufferedBody) Close() error { return nil }

func BufferedBody(data []byte) io.ReadCloser {
	return bufferedBody{bytes.NewBuffer(data)}
}

// ReadBody consumes the remaining bytes. Treat the returned slice as read-only.
func ReadBody(body io.ReadCloser) ([]byte, error) {
	if buffered, ok := body.(bufferedBody); ok {
		return buffered.Next(buffered.Len()), nil
	}
	return io.ReadAll(body)
}

func SetRequestBody(request *http.Request, data []byte) {
	request.Body = BufferedBody(data)
	request.ContentLength = int64(len(data))
	request.GetBody = func() (io.ReadCloser, error) {
		return BufferedBody(data), nil
	}
}

func NewJSONRequest(ctx context.Context, url string, data []byte) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return nil, err
	}
	SetRequestBody(request, data)
	request.Header.Set("Content-Type", "application/json")
	return request, nil
}

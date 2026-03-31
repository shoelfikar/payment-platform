// Package dropproxy forwards requests to a provider, records the answers and
// then cuts the connection. The caller sees a lost response, while the
// provider has handled the request.
package dropproxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// Record is one answer that the caller never got. It has no headers, because
// they hold credentials.
type Record struct {
	At         time.Time `json:"at"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	StatusCode int       `json:"status_code"`
	Body       string    `json:"body"`
}

var errDrop = errors.New("response dropped on purpose")

// New calls record before it cuts the connection. An unreachable provider
// gives 502, because then no response was lost.
func New(target *url.URL, record func(Record)) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			// Without this the recorded body could be compressed.
			r.Out.Header.Del("Accept-Encoding")
		},
		ModifyResponse: func(res *http.Response) error {
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				return err
			}
			record(Record{
				At:         time.Now().UTC(),
				Method:     res.Request.Method,
				Path:       res.Request.URL.Path,
				StatusCode: res.StatusCode,
				Body:       string(body),
			})
			return errDrop
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, errDrop) {
				panic(http.ErrAbortHandler) // closes the connection without an answer
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
}

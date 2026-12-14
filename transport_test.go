package httpseek

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMustReadTransport(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(&errorResponseWriter{rw: w, n: rand.Intn(2)}, r, "test", time.Time{}, bytes.NewReader([]byte("Hello World!")))
	}))

	s.Client().Transport = NewMustReaderTransport(s.Client().Transport, func(r *http.Request, retry int, err error) error {
		// The server yields 0 or 1 byte per response; a run of zero-byte
		// responses within one Read must not exhaust the retry budget.
		if retry >= 100 {
			return err
		}
		t.Log("Retry", "error", err, "times", retry)
		return nil
	})

	resp, err := s.Client().Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "Hello World!" {
		t.Fatalf("got %q, want %q", got, "Hello World!")
	}
}

func TestMustReadTransportWithRange(t *testing.T) {
	content := []byte("Hello World!")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(&errorResponseWriter{rw: w, n: rand.Intn(2)}, r, "test", time.Time{}, bytes.NewReader(content))
	}))

	s.Client().Transport = NewMustReaderTransport(s.Client().Transport, func(r *http.Request, retry int, err error) error {
		if retry >= 100 {
			return err
		}
		t.Log("Retry", "error", err, "times", retry)
		return nil
	})

	tests := []struct {
		rangeHeader string
		want        string
	}{
		{"bytes=6-", "World!"},
		{"bytes=0-4", "Hello"},
		{"bytes=6-10", "World"},
		{"bytes=-6", "World!"},
	}

	for _, tt := range tests {
		t.Run(tt.rangeHeader, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, s.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", tt.rangeHeader)

			resp, err := s.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusPartialContent {
				t.Fatalf("expected 206, got %d", resp.StatusCode)
			}

			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}

			if string(got) != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMustReadTransport416PassThrough(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "test", time.Time{}, bytes.NewReader([]byte("Hello World!")))
	}))
	defer s.Close()

	s.Client().Transport = NewMustReaderTransport(s.Client().Transport, nil)

	req, err := http.NewRequest(http.MethodGet, s.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=100-200")

	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected 416, got %d", resp.StatusCode)
	}
	if resp.ContentLength != 0 {
		t.Fatalf("got ContentLength %d, want 0", resp.ContentLength)
	}
	if contentLength := resp.Header.Get("Content-Length"); contentLength != "" {
		t.Fatalf("got Content-Length header %q, want none", contentLength)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("pass-through body must be readable: %v", err)
	}
	if len(body) != 0 {
		t.Fatalf("got %q, want empty body", body)
	}
}

func TestRetryWithBackoffCanceled(t *testing.T) {
	for _, base := range []time.Duration{0, time.Hour} {
		t.Run(base.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.invalid", nil)
			if err != nil {
				t.Fatal(err)
			}

			requests := 0
			baseTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				return nil, errors.New("temporary error")
			})
			transport := NewMustReaderTransport(baseTransport, RetryWithBackoff(3, base))

			_, err = transport.RoundTrip(req)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want context.Canceled", err)
			}
			if requests != 1 {
				t.Fatalf("got %d requests, want 1", requests)
			}
		})
	}
}

func TestRetryWithBackoffLimit(t *testing.T) {
	wantErr := errors.New("temporary error")
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}

	requests := 0
	baseTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return nil, wantErr
	})
	transport := NewMustReaderTransport(baseTransport, RetryWithBackoff(3, 0))

	_, err = transport.RoundTrip(req)
	if !errors.Is(err, wantErr) {
		t.Fatalf("got %v, want %v", err, wantErr)
	}
	if requests != 4 {
		t.Fatalf("got %d requests, want 4", requests)
	}
}

// cutAfter yields at most n bytes from r, then fails like a dropped connection.
type cutAfter struct {
	r io.ReadCloser
	n int
}

func (c *cutAfter) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, errors.New("connection reset")
	}
	if len(p) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= n
	return n, err
}

func (c *cutAfter) Close() error { return c.r.Close() }

// cutFirstResponse cuts the body of the first (Range-less) response after n bytes.
func cutFirstResponse(base http.RoundTripper, n int) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if err == nil && r.Header.Get(rangeKey) == "" {
			resp.Body = &cutAfter{r: resp.Body, n: n}
		}
		return resp, err
	})
}

func TestMustReadTransportRetriesTransientStatusOnResume(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 100)
	var requests int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 2 {
			// The first resume attempt hits a transient failure.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "test", time.Time{}, bytes.NewReader(content))
	}))
	defer s.Close()

	var retries []error
	handler := RetryWithBackoff(5, 0)
	client := &http.Client{Transport: NewMustReaderTransport(cutFirstResponse(s.Client().Transport, 100),
		func(r *http.Request, retry int, err error) error {
			retries = append(retries, err)
			return handler(r, retry, err)
		})}

	resp, err := client.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read failed after %d retries (%v): %v", len(retries), retries, err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("got %d bytes, want %d", len(got), len(content))
	}
	// Initial GET, the 503 resume, and the successful resume.
	if requests != 3 {
		t.Fatalf("got %d requests, want 3: each retry must reach the server", requests)
	}
	var statusErr *StatusError
	if len(retries) != 2 || !errors.As(retries[1], &statusErr) || statusErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("got retries %v, want a connection error then a 503 StatusError", retries)
	}
}

func TestMustReadTransportStopsOnPermanentError(t *testing.T) {
	tests := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request, content []byte)
		wantErr error
	}{
		{
			name: "content changed",
			handler: func(w http.ResponseWriter, r *http.Request, content []byte) {
				if r.Header.Get(rangeKey) != "" {
					// The resource was replaced: a new ETag fails If-Range.
					w.Header().Set(etagKey, `"v2"`)
				} else {
					w.Header().Set(etagKey, `"v1"`)
				}
				http.ServeContent(w, r, "test", time.Time{}, bytes.NewReader(content))
			},
			wantErr: ErrContentChanged,
		},
		{
			name: "not found",
			handler: func(w http.ResponseWriter, r *http.Request, content []byte) {
				if r.Header.Get(rangeKey) != "" {
					http.NotFound(w, r)
					return
				}
				http.ServeContent(w, r, "test", time.Time{}, bytes.NewReader(content))
			},
			wantErr: ErrUnsupported,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := bytes.Repeat([]byte("0123456789"), 100)
			var requests int
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				tt.handler(w, r, content)
			}))
			defer s.Close()

			var handlerCalls int
			handler := RetryWithBackoff(5, 0)
			client := &http.Client{Transport: NewMustReaderTransport(cutFirstResponse(s.Client().Transport, 100),
				func(r *http.Request, retry int, err error) error {
					handlerCalls++
					return handler(r, retry, err)
				})}
			resp, err := client.Get(s.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			got, err := io.ReadAll(resp.Body)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("got %v, want %v", err, tt.wantErr)
			}
			if !IsPermanentError(err) {
				t.Fatalf("IsPermanentError(%v) = false, want true", err)
			}
			if len(got) != 100 {
				t.Fatalf("got %d bytes, want the 100 read before the drop", len(got))
			}
			// The connection drop is retried once; the permanent error is not.
			if handlerCalls != 2 || requests != 2 {
				t.Fatalf("got %d handler calls and %d requests, want 2 and 2", handlerCalls, requests)
			}
		})
	}
}

func TestIsPermanentError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{errors.New("connection reset"), false},
		{io.ErrUnexpectedEOF, false},
		{context.DeadlineExceeded, false},
		{&StatusError{StatusCode: http.StatusServiceUnavailable}, false},
		{&StatusError{StatusCode: http.StatusTooManyRequests}, false},
		{&StatusError{StatusCode: http.StatusNotFound}, true},
		{&StatusError{StatusCode: http.StatusNotImplemented}, true},
		{ErrUnsupported, true},
		{ErrContentChanged, true},
		{ErrRangeNotSatisfiable, true},
		{ErrCodeForByteRange, true},
		{ErrInvalidContentRange, true},
	}
	for _, tt := range tests {
		if got := IsPermanentError(tt.err); got != tt.want {
			t.Errorf("IsPermanentError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestRetryWithBackoffSkipsPermanentErrors(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	// An hour-long backoff makes any wait for a permanent error hang the test.
	handler := RetryWithBackoff(5, time.Hour)
	err := &StatusError{StatusCode: http.StatusNotFound, Status: "404 Not Found"}
	if got := handler(req, 0, err); got != err {
		t.Fatalf("got %v, want %v returned at once", got, err)
	}
}

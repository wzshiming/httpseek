package httpseek

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestReaderAt(t *testing.T, url string, transport http.RoundTripper) *ReaderAt {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return NewReaderAt(context.Background(), transport, req)
}

func TestReaderAt(t *testing.T) {
	content := []byte("Hello World!")
	s, _ := newCountingServer(t, content)
	ra := newTestReaderAt(t, s.URL, s.Client().Transport)

	tests := []struct {
		off     int64
		n       int
		want    string
		wantErr error
	}{
		{0, 5, "Hello", nil},
		{6, 6, "World!", nil},
		{6, 10, "World!", io.EOF},
		{11, 1, "!", nil},
		{12, 1, "", io.EOF},
		{100, 4, "", io.EOF},
		{0, 0, "", nil},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d+%d", tt.off, tt.n), func(t *testing.T) {
			p := make([]byte, tt.n)
			n, err := ra.ReadAt(p, tt.off)
			if err != tt.wantErr || string(p[:n]) != tt.want {
				t.Fatalf("got %q, %v; want %q, %v", p[:n], err, tt.want, tt.wantErr)
			}
		})
	}
	if _, err := ra.ReadAt(make([]byte, 1), -1); err == nil {
		t.Fatal("want an error for a negative offset")
	}
	if size, err := ra.Size(); err != nil || size != int64(len(content)) {
		t.Fatalf("got size %d, %v; want %d", size, err, len(content))
	}
}

// Beyond EOF before the size is known: the server answers 416.
func TestReaderAtBeyondEOFUnknownSize(t *testing.T) {
	s, _ := newCountingServer(t, []byte("Hello"))
	ra := newTestReaderAt(t, s.URL, s.Client().Transport)
	if n, err := ra.ReadAt(make([]byte, 4), 10); n != 0 || err != io.EOF {
		t.Fatalf("got %d, %v; want 0, EOF", n, err)
	}
	if size, err := ra.Size(); err != nil || size != 5 {
		t.Fatalf("got size %d, %v; want 5 learned from the 416", size, err)
	}
}

func TestReaderAtConcurrent(t *testing.T) {
	content := make([]byte, 1<<20)
	for i := range content {
		content[i] = byte(i * 7)
	}
	s, conns := newCountingServer(t, content)
	const workers, chunk = 8, 4 << 10
	// The default transport keeps only 2 idle connections per host.
	transport := s.Client().Transport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = workers
	ra := newTestReaderAt(t, s.URL, transport)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			p := make([]byte, chunk)
			for off := int64(w * chunk); off < int64(len(content)); off += workers * chunk {
				n, err := ra.ReadAt(p, off)
				if err != nil && err != io.EOF {
					errs <- err
					return
				}
				if !bytes.Equal(p[:n], content[off:off+int64(n)]) {
					errs <- fmt.Errorf("mismatch at %d", off)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	// Every range is read to its end, so connections go back to the pool.
	// The transport may dial a spare while waiting for an idle connection,
	// so allow some slack; without reuse there would be one per request.
	requests := len(content) / chunk
	if got := atomic.LoadInt32(conns); got > 2*workers {
		t.Fatalf("got %d connections for %d requests by %d workers, want connections reused", got, requests, workers)
	}
}

func TestReaderAtZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{"a.txt": "alpha", "dir/b.txt": string(bytes.Repeat([]byte("beta "), 10000))}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	s, _ := newCountingServer(t, buf.Bytes())
	ra := newTestReaderAt(t, s.URL, s.Client().Transport)
	size, err := ra.Size()
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != files[f.Name] {
			t.Fatalf("%s: got %d bytes, want %d", f.Name, len(got), len(files[f.Name]))
		}
	}
}

func TestReaderAtContentChanged(t *testing.T) {
	var version int32 = 1
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := atomic.LoadInt32(&version)
		w.Header().Set(etagKey, fmt.Sprintf(`"v%d"`, v))
		http.ServeContent(w, r, "test", time.Time{}, bytes.NewReader(bytes.Repeat([]byte{byte('0' + v)}, 100)))
	}))
	defer s.Close()
	ra := newTestReaderAt(t, s.URL, s.Client().Transport)

	if _, err := ra.ReadAt(make([]byte, 10), 0); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(&version, 2)
	if _, err := ra.ReadAt(make([]byte, 10), 50); !errors.Is(err, ErrContentChanged) {
		t.Fatalf("got %v, want ErrContentChanged", err)
	}
}

func TestReaderAtSizeWithoutHEAD(t *testing.T) {
	content := []byte("Hello World!")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		http.ServeContent(w, r, "test", time.Time{}, bytes.NewReader(content))
	}))
	defer s.Close()
	ra := newTestReaderAt(t, s.URL, s.Client().Transport)
	if size, err := ra.Size(); err != nil || size != int64(len(content)) {
		t.Fatalf("got size %d, %v; want %d from the one-byte range", size, err, len(content))
	}
}

func TestReaderAtResumesWithMustReaderTransport(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 1000)
	s, _ := newCountingServer(t, content)
	var cut int32
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := s.Client().Transport.RoundTrip(r)
		if err == nil && atomic.AddInt32(&cut, 1) == 1 {
			// The first range response drops after 100 bytes.
			resp.Body = &cutAfter{r: resp.Body, n: 100}
		}
		return resp, err
	})
	ra := newTestReaderAt(t, s.URL, NewMustReaderTransport(base, RetryWithBackoff(3, 0)))

	p := make([]byte, 5000)
	n, err := ra.ReadAt(p, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(p[:n], content[1000:6000]) {
		t.Fatal("content mismatch after resume")
	}
}

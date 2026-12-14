package httpseek

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// newCountingServer serves content and counts the TCP connections it accepts.
func newCountingServer(t *testing.T, content []byte) (*httptest.Server, *int32) {
	t.Helper()
	var conns int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(etagKey, `"v1"`)
		http.ServeContent(w, r, "test", time.Time{}, bytes.NewReader(content))
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(&conns, 1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	return s, &conns
}

func TestSeekerReusesConnectionOnBackwardSeek(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 1000) // 10 KB
	s, conns := newCountingServer(t, content)

	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	rsc := NewSeeker(ctx, s.Client().Transport, req)
	defer rsc.Close()

	buf := make([]byte, 10)
	for i := 0; i < 5; i++ {
		// Each backward seek abandons the rest of the current stream.
		if _, err := rsc.Seek(int64(i*100), io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(rsc, buf); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf, content[i*100:i*100+10]) {
			t.Fatalf("got %q at %d", buf, i*100)
		}
		if _, err := rsc.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
	}
	if got := atomic.LoadInt32(conns); got != 1 {
		t.Fatalf("got %d connections, want 1: abandoned small bodies must be drained for reuse", got)
	}
}

// countingTransport counts the body bytes the client reads from the network.
type countingTransport struct {
	base http.RoundTripper
	read int64
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err == nil {
		resp.Body = &countingBody{rc: resp.Body, n: &c.read}
	}
	return resp, err
}

type countingBody struct {
	rc io.ReadCloser
	n  *int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	atomic.AddInt64(b.n, int64(n))
	return n, err
}

func (b *countingBody) Close() error { return b.rc.Close() }

func TestSeekerDoesNotDrainLargeRemainder(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 100000) // 1 MB
	s, _ := newCountingServer(t, content)
	ct := &countingTransport{base: s.Client().Transport}

	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	rsc := NewSeeker(ctx, ct, req)
	if _, err := io.ReadFull(rsc, make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	if err := rsc.Close(); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&ct.read); got > maxDrainBytes {
		t.Fatalf("read %d body bytes, want at most %d: a large remainder must not be drained", got, maxDrainBytes)
	}
}

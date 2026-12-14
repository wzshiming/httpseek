package httpseek

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
)

var _ io.ReaderAt = (*ReaderAt)(nil)

// errNegativeOffset is returned for a read or seek before the start.
var errNegativeOffset = errors.New("negative offset")

// NewReaderAt creates a ReaderAt over an HTTP endpoint using GET requests.
// Each ReadAt issues one Range request for exactly the bytes it needs, so
// calls are independent and may run in parallel.
// Wrap transport with NewMustReaderTransport to resume interrupted ranges.
func NewReaderAt(ctx context.Context, transport http.RoundTripper, req *http.Request) *ReaderAt {
	return NewOpenReaderAt(httpOpener{ctx: ctx, transport: transport, req: req})
}

// NewReaderAtWithHTTPClient creates a ReaderAt that follows redirects via an HTTPClient.
func NewReaderAtWithHTTPClient(ctx context.Context, httpClient HTTPClient, req *http.Request) *ReaderAt {
	return NewReaderAt(ctx, httpClientToRoundTripper{httpClient}, req)
}

// NewOpenReaderAt assembles an io.ReaderAt on top of an Opener.
// It is safe for concurrent use when the Opener is.
func NewOpenReaderAt(opener Opener) *ReaderAt {
	return &ReaderAt{opener: opener, size: -1}
}

// ReaderAt implements io.ReaderAt by opening a bounded range of the resource
// per call. Unlike Seeker it keeps no open stream, and it is safe for
// concurrent use when its Opener is (the HTTP constructors' Openers are).
//
// As with Seeker, the content version reported by the first open is required
// of later opens; a change surfaces as ErrContentChanged.
type ReaderAt struct {
	opener Opener

	mu        sync.Mutex
	size      int64  // -1 if unknown
	validator string // content version captured on the first open
}

// ReadAt reads len(p) bytes at offset off. It returns io.EOF when the read
// reaches the end of the resource, like os.File.
func (r *ReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errNegativeOffset
	}
	if len(p) == 0 {
		return 0, nil
	}
	validator, size := r.state()
	if size >= 0 && off >= size {
		return 0, io.EOF
	}
	end := off + int64(len(p)) - 1
	if size >= 0 && end >= size {
		end = size - 1
	}

	res, err := r.opener.OpenRange(validator, off, end)
	if res.Body != nil && err != nil {
		// A failed open carries no stream per the Opener contract.
		_ = res.Body.Close()
		res.Body = nil
	}
	if err != nil && !errors.Is(err, ErrRangeNotSatisfiable) {
		return 0, err
	}
	if verr := r.update(res.Validator, res.Size); verr != nil {
		if res.Body != nil {
			_ = res.Body.Close()
		}
		return 0, verr
	}
	if err != nil {
		// The range starts beyond the end of the resource.
		return 0, io.EOF
	}
	defer res.Body.Close()
	if res.Start != off {
		return 0, fmt.Errorf("%w: unexpected start: got %d, want %d", ErrInvalidContentRange, res.Start, off)
	}

	want := end - off + 1
	n, err := io.ReadFull(res.Body, p[:want])
	switch {
	case err == nil:
		if want < int64(len(p)) {
			// Clipped to the known size.
			return n, io.EOF
		}
		return n, nil
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		got := off + int64(n)
		if res.Size >= 0 && got >= res.Size || res.End >= 0 && res.End < end && got > res.End {
			// The source resolved a shorter range: the resource ends here.
			return n, io.EOF
		}
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

// Size reports the total size of the resource, probing it if still unknown:
// first with Opener.Size, then with a one-byte open whose result may report
// the total. It returns ErrSizeUnknown when neither tells.
func (r *ReaderAt) Size() (int64, error) {
	validator, size := r.state()
	if size >= 0 {
		return size, nil
	}

	sres, err := r.opener.Size(validator)
	if err == nil {
		if verr := r.update(sres.Validator, sres.Size); verr != nil {
			return -1, verr
		}
		if sres.Size >= 0 {
			return sres.Size, nil
		}
	} else if !errors.Is(err, ErrUnsupported) || isTemporary(err) {
		return -1, err
	}

	// The probe was inconclusive; a one-byte open may still report the size.
	res, err := r.opener.OpenRange(validator, 0, 0)
	if res.Body != nil {
		_ = res.Body.Close()
	}
	if err != nil && !errors.Is(err, ErrRangeNotSatisfiable) {
		return -1, err
	}
	if verr := r.update(res.Validator, res.Size); verr != nil {
		return -1, verr
	}
	if res.Size < 0 {
		return -1, ErrSizeUnknown
	}
	return res.Size, nil
}

func (r *ReaderAt) state() (validator string, size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.validator, r.size
}

// update records a learned size and checks the reported content version,
// capturing the first one like OpenSeeker.checkValidator.
func (r *ReaderAt) update(validator string, size int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.validator == "" {
		r.validator = validator
	} else if validator != "" && validator != r.validator {
		return fmt.Errorf("%w: validator changed from %q to %q", ErrContentChanged, r.validator, validator)
	}
	if size >= 0 {
		r.size = size
	}
	return nil
}

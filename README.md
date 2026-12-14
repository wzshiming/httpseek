# httpseek

[![GoDoc](https://godoc.org/github.com/wzshiming/httpseek?status.svg)](https://godoc.org/github.com/wzshiming/httpseek)
[![GitHub license](https://img.shields.io/github/license/wzshiming/httpseek.svg)](https://github.com/wzshiming/httpseek/blob/master/LICENSE)

This is a simple HTTP seeker that can be used to seek through a file using HTTP range requests.

## Usage

`Seeker` implements `io.ReadSeekCloser` on top of an HTTP endpoint:

``` go
req, _ := http.NewRequest(http.MethodGet, "https://example.com/large-file", nil)
rsc := httpseek.NewSeeker(context.Background(), http.DefaultTransport, req)
defer rsc.Close()

// Read/Seek like a local file; each jump is served by a Range request.
rsc.Seek(-16, io.SeekEnd)
io.ReadAll(rsc)
```

Also available: `NewRangeSeeker` (bounded range), `NewSuffixSeeker` (last N bytes),
and `NewSeekerWithHTTPClient` (follows redirects via an `*http.Client`).

Seeking from `io.SeekEnd` learns an unknown size with a HEAD probe, falling
back to a ranged request when HEAD is unsupported; `Size()` reports -1 while
the total is still unknown.

`ReaderAt` implements `io.ReaderAt`: each `ReadAt` issues one bounded Range
request, so it is safe for concurrent use and plugs into APIs such as
`archive/zip`:

``` go
ra := httpseek.NewReaderAt(context.Background(), http.DefaultTransport, req)
size, _ := ra.Size()
zr, _ := zip.NewReader(ra, size)
```

Small unread remainders (up to 64 KiB) of abandoned responses are drained
before closing, so backward seeks keep reusing the same keep-alive connection.

The seek logic is protocol-agnostic: implement `Opener` (ranged opens plus a
size probe) and wrap it with `NewOpenSeeker` / `NewRangeOpenSeeker` /
`NewSuffixOpenSeeker` to get the same `io.ReadSeekCloser` over any resource,
or with `NewOpenReaderAt` for an `io.ReaderAt`.

`NewMustReaderTransport` wraps a `http.RoundTripper` so interrupted GET downloads
are transparently resumed with Range requests:

``` go
client := &http.Client{
    Transport: httpseek.NewMustReaderTransport(http.DefaultTransport,
        httpseek.RetryWithBackoff(3, time.Second)),
}
resp, _ := client.Get("https://example.com/large-file")
defer resp.Body.Close()
// resp.Body retries and resumes on transient read errors.
```

`RetryWithBackoff` gives up at once on errors a retry cannot fix (see
`IsPermanentError`): a changed resource, an unsatisfiable range, or an HTTP
status that is not transient. Transient statuses (408, 429, 500, 502, 503,
504) surface as `*StatusError` and are retried like connection errors.

Content consistency across reconnects is guarded with `If-Range` and
ETag/Last-Modified validation; a changed file surfaces `ErrContentChanged`
instead of mixed content.

## MIT License

Licensed under the MIT License. See [LICENSE](https://github.com/wzshiming/httpseek/blob/master/LICENSE) for the full license text.

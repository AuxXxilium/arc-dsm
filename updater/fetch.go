package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	// partSize is what Synology uploads to S3 in. An object's ETag is the MD5
	// of its parts' MD5s and their number, so a file's can be worked out.
	partSize = 5 << 20
	// A download is made of range requests of pieceSize, pieceConns at a time.
	pieceSize  = 32 << 20
	pieceConns = 4
	minPat     = 1 << 20
	maxPat     = 2 << 30
)

var reS3ETag = regexp.MustCompile(`^[0-9a-f]{32}-\d+$`)

type statusError int

func (s statusError) Error() string { return fmt.Sprintf("HTTP %d", int(s)) }

// errNoPat is an answer with a good status that is no PAT, a portal's page.
var errNoPat = errors.New("the answer is no PAT")

// retryWait is the pause after the first try; the tests shorten it.
var retryWait = 2 * time.Second

func pageTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 60*time.Second)
}

// retry tries four times, except where the server's answer is a final one.
func retry(ctx context.Context, f func() error) error {
	var err error
	for i := range 4 {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryWait << (i - 1)):
			}
		}
		if err = f(); err == nil || errors.Is(err, errNoPat) {
			return err
		}
		var s statusError
		if errors.As(err, &s) && s >= 400 && s < 500 && s != 408 && s != 429 {
			return err
		}
	}
	return err
}

func request(ctx context.Context, c *http.Client, method, u string, h map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "arc-dsm-updater")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	return c.Do(req)
}

// Remote is what the CDN says about a file.
type Remote struct {
	ETag     string
	Size     int64
	Modified time.Time
}

func head(ctx context.Context, c *http.Client, u string) (r Remote, err error) {
	err = retry(ctx, func() error {
		ctx, cancel := pageTimeout(ctx)
		defer cancel()
		resp, err := request(ctx, c, http.MethodHead, u, nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return statusError(resp.StatusCode)
		}
		r.ETag = strings.Trim(resp.Header.Get("ETag"), `"`)
		r.Size = resp.ContentLength
		r.Modified, err = http.ParseTime(resp.Header.Get("Last-Modified"))
		if err != nil || r.ETag == "" || r.Size < minPat || r.Size > maxPat ||
			strings.HasPrefix(resp.Header.Get("Content-Type"), "text/") {
			return errNoPat
		}
		return nil
	})
	return r, err
}

// Sums are a whole file's.
type Sums struct {
	MD5, ETag string
}

// download fetches u to path in pieces and checks that it is whole. Every
// piece is asked for by the ETag of the first answer, so a file that is
// swapped meanwhile, or another node's older copy, cannot be mixed in.
func download(ctx context.Context, c *http.Client, u, path string) (Sums, Remote, error) {
	r, err := head(ctx, c, u)
	if err != nil {
		return Sums{}, r, err
	}
	f, err := os.Create(path)
	if err != nil {
		return Sums{}, r, err
	}
	defer f.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	parallel(pieceConns, int((r.Size+pieceSize-1)/pieceSize), func(i int) {
		at := int64(i) * pieceSize
		end := min(at+pieceSize, r.Size)
		if err := retry(ctx, func() error {
			// 32 MiB in more than this is a stuck connection.
			ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			resp, err := request(ctx, c, http.MethodGet, u, map[string]string{
				"Range": fmt.Sprintf("bytes=%d-%d", at, end-1), "If-Range": `"` + r.ETag + `"`})
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent {
				return fmt.Errorf("piece: %w", statusError(resp.StatusCode))
			}
			want := fmt.Sprintf("bytes %d-%d/%d", at, end-1, r.Size)
			if got := resp.Header.Get("Content-Range"); got != want {
				return fmt.Errorf("piece %q instead of %q", got, want)
			}
			n, err := io.Copy(io.NewOffsetWriter(f, at), io.LimitReader(resp.Body, end-at))
			at += n
			if at < end && err == nil {
				err = io.ErrUnexpectedEOF
			}
			return err
		}); err != nil {
			cancel(err)
		}
	})
	if ctx.Err() != nil {
		return Sums{}, r, context.Cause(ctx)
	}
	s, err := sumFile(path)
	if err == nil && reS3ETag.MatchString(r.ETag) && s.ETag != r.ETag {
		err = fmt.Errorf("damaged: its ETag is %s, the CDN says %s", s.ETag, r.ETag)
	}
	return s, r, err
}

func sumFile(path string) (Sums, error) {
	f, err := os.Open(path)
	if err != nil {
		return Sums{}, err
	}
	defer f.Close()
	whole, parts, n := md5.New(), md5.New(), 0
	for {
		part := md5.New()
		m, err := io.CopyN(io.MultiWriter(whole, part), f, partSize)
		if m > 0 {
			parts.Write(part.Sum(nil))
			n++
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return Sums{}, err
		}
	}
	return Sums{hex.EncodeToString(whole.Sum(nil)), fmt.Sprintf("%x-%d", parts.Sum(nil), n)}, nil
}

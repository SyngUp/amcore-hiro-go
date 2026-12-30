package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// File describes one output. A failed transfer leaves an existing file
// untouched. Progress runs synchronously and total is zero when unknown.
type File struct {
	Path      string
	Overwrite bool
	Progress  func(written, total int64)
}

// Result describes a committed file without its temporary URL or headers.
type Result struct {
	Path      string
	Bytes     int64
	Title     string
	Selection playback.SelectionResult
}

func (dst File) save(ctx context.Context, write func(*os.File) error) (n int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if dst.Path == "" {
		return 0, errors.New("download: empty destination")
	}
	if !dst.Overwrite {
		if _, err := os.Lstat(dst.Path); err == nil {
			return 0, fmt.Errorf("download: %w", os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	dir := filepath.Dir(dst.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".amcore-*.part")
	if err != nil {
		return 0, err
	}
	name := tmp.Name()
	defer func() {
		if e := os.Remove(name); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}()
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
	}()
	if err = write(tmp); err != nil {
		return 0, err
	}
	stat, err := tmp.Stat()
	if err != nil {
		return 0, err
	}
	if stat.Size() == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	err = tmp.Close()
	tmp = nil
	if err != nil {
		return 0, err
	}
	if err = ctx.Err(); err != nil {
		return 0, err
	}
	if dst.Overwrite {
		err = os.Rename(name, dst.Path)
	} else {
		// Install without a check-then-rename race with a competing writer.
		err = os.Link(name, dst.Path)
	}
	if err != nil {
		return 0, err
	}
	return stat.Size(), nil
}

type progressWriter struct {
	w        io.Writer
	total, n int64
	progress func(int64, int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.n += int64(n)
	if n > 0 && p.progress != nil {
		p.progress(p.n, p.total)
	}
	return n, err
}

// Stream copies a finite resolved song or upload. When st.Open is set, it takes
// precedence over st.URL; otherwise the supplied client must route the
// session's in-process URLs. A truncated body is never committed.
func Stream(ctx context.Context, hc *http.Client, st *playback.Stream, dst File) (Result, error) {
	if st == nil || (st.Open == nil && st.URL == "") || st.Quality == "live" {
		return Result{}, errors.New("download: finite audio stream required")
	}
	if st.Open == nil && hc == nil {
		return Result{}, errors.New("download: HTTP client required")
	}
	n, err := dst.save(ctx, func(out *os.File) error {
		var (
			res *http.Response
			err error
		)
		if st.Open != nil {
			hdr := st.Headers.Clone()
			if hdr == nil {
				hdr = make(http.Header)
			}
			res, err = st.Open(ctx, hdr)
		} else {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, st.URL, nil)
			if reqErr != nil {
				return reqErr
			}
			req.Header = st.Headers.Clone()
			res, err = hc.Do(req)
		}
		if err != nil {
			return err
		}
		if res == nil || res.Body == nil {
			return io.ErrUnexpectedEOF
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return mediahttp.Failure(res)
		}
		total := max(st.Size, res.ContentLength, 0)
		if st.Size > 0 && res.ContentLength >= 0 && st.Size != res.ContentLength {
			return io.ErrUnexpectedEOF
		}
		w := &progressWriter{w: out, total: total, progress: dst.Progress}
		got, err := io.Copy(w, res.Body)
		if err != nil {
			return err
		}
		if total > 0 && got != total {
			return io.ErrUnexpectedEOF
		}
		return ctx.Err()
	})
	if err != nil {
		return Result{}, errtext.Media(err)
	}
	return Result{Path: dst.Path, Bytes: n, Selection: st.Selection()}, nil
}

// ProgressiveM4A commits a seekable, fast-start M4A from an existing transfer.
// This lets download managers keep their own fetch, retry and observer policy.
func ProgressiveM4A(ctx context.Context, r io.Reader, dst File, keyOf mp4.KeySource, opts mp4.ProgressiveDecryptOptions) (*mp4.ProgressiveDecryptResult, error) {
	var result *mp4.ProgressiveDecryptResult
	_, err := dst.save(ctx, func(f *os.File) error {
		var err error
		result, err = mp4.DecryptToProgressiveM4A(ctx, r, f, keyOf, opts)
		return err
	})
	if err != nil {
		return nil, errtext.Media(err)
	}
	return result, nil
}

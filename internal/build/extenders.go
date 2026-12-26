package build

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/filipecabaco/snowglobe/internal/rootfs"
)

// An extender (armless's) knows a program's code from earlier runs of it, so the JIT compiles it
// better from the start: `snowglobe learn` makes one. It is data, and only a hint.
const (
	extenderMagic = "ARMEXT01"
	maxExtender   = 32 << 20
)

// extender is one a site is built with: a file here or a URL (--extender), or a file in the image
// (the label snowglobe.extender: never a path here or a URL, as an image is not the user's word).
type extender struct {
	from    string
	inImage bool
}

// extendersOf are the --extender flags', else the label's.
func extendersOf(flags []string, label string) ([]extender, error) {
	from, inImage := flags, false
	if len(flags) == 0 && label != "" {
		inImage = true
		if err := json.Unmarshal([]byte(label), &from); err != nil {
			return nil, fmt.Errorf("label %sextender must be a JSON array of paths in the image: %w", labelPrefix, err)
		}
	}
	var all []extender
	for _, f := range from {
		if inImage && !strings.HasPrefix(f, "/") {
			return nil, fmt.Errorf("label %sextender: %q is not an absolute path in the image", labelPrefix, f)
		}
		all = append(all, extender{f, inImage})
	}
	return all, nil
}

// placeExtenders writes the extenders into the site's system directory, for the snapshot to merge
// into the site's one: the names it wrote.
func placeExtenders(all []extender, fs *rootfs.Result, system string) ([]string, error) {
	var names []string
	for i, e := range all {
		data, err := e.read(fs)
		if err != nil {
			return nil, fmt.Errorf("extender %s: %w", e.from, err)
		}
		if !bytes.HasPrefix(data, []byte(extenderMagic)) {
			return nil, fmt.Errorf("extender %s: not an extender (snowglobe learn makes one)", e.from)
		}
		name := fmt.Sprintf("extender-%d.in", i)
		if err := os.WriteFile(filepath.Join(system, name), data, 0o644); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

func (e extender) read(fs *rootfs.Result) ([]byte, error) {
	switch {
	case e.inImage:
		return readGuestFile(fs, e.from)
	case strings.HasPrefix(e.from, "https://"), strings.HasPrefix(e.from, "http://"):
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.from, http.NoBody)
		if err != nil {
			return nil, err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return nil, errors.New(res.Status)
		}
		return readBounded(res.Body)
	default:
		f, err := os.Open(e.from)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		return readBounded(f)
	}
}

func readBounded(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxExtender+1))
	if err == nil && len(data) > maxExtender {
		return nil, fmt.Errorf("larger than %d MB", maxExtender>>20)
	}
	return data, err
}

// readGuestFile is a regular file of the converted filesystem: its chunks, each a zstd frame, are one
// zstd stream put together.
func readGuestFile(fs *rootfs.Result, path string) ([]byte, error) {
	var frames []io.Reader
	for _, f := range fs.Files {
		if f.Path != path {
			continue
		}
		data, err := os.ReadFile(fs.Blobs[f.Blob])
		if err != nil {
			return nil, err
		}
		frames = append(frames, bytes.NewReader(data))
	}
	if frames == nil {
		return nil, errors.New("no such file in the image")
	}
	r, err := zstd.NewReader(io.MultiReader(frames...))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return readBounded(r)
}

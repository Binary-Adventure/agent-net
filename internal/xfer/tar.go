package xfer

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var tarEpoch = time.Unix(0, 0).UTC()

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 1<<20)
		return &b
	},
}

func copyBuffered(dst io.Writer, src io.Reader) (int64, error) {
	buf := copyBufPool.Get().(*[]byte)
	n, err := io.CopyBuffer(dst, src, *buf)
	copyBufPool.Put(buf)
	return n, err
}

// packDir creates a deterministic tar: sorted walk, regular files and dirs
// only, fixed modes and mtime, no uid/gid/uname.
func packDir(ctx context.Context, src, dst string) error {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(out)
	walkErr := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if d.IsDir() {
			hdr := &tar.Header{
				Typeflag: tar.TypeDir,
				Name:     name + "/",
				Mode:     0o755,
				ModTime:  tarEpoch,
			}
			return tw.WriteHeader(hdr)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type: %s", name)
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Mode:     0o644,
			Size:     info.Size(),
			ModTime:  tarEpoch,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := copyBuffered(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if walkErr != nil {
		_ = tw.Close()
		_ = out.Close()
		_ = os.Remove(dst)
		return walkErr
	}
	if err := tw.Close(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// extractTar extracts only regular files and directories into destRoot,
// rejecting absolute paths, .., backslashes, links and special files.
func extractTar(ctx context.Context, tarPath, destRoot string, maxBytes int64) error {
	if err := os.MkdirAll(destRoot, 0o700); err != nil {
		return err
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		raw := hdr.Name
		if raw == "" || strings.Contains(raw, "\\") || strings.ContainsRune(raw, 0) {
			return fmt.Errorf("unsafe tar entry %q", raw)
		}
		clean := filepath.Clean(filepath.FromSlash(raw))
		if filepath.IsAbs(clean) || clean == "." || clean == ".." ||
			strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || !filepath.IsLocal(clean) {
			return fmt.Errorf("unsafe tar entry %q", raw)
		}
		target := filepath.Join(destRoot, clean)
		rel, err := filepath.Rel(destRoot, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("unsafe tar entry %q", raw)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 {
				return fmt.Errorf("negative size for %q", raw)
			}
			if total+hdr.Size > maxBytes {
				return fmt.Errorf("tar entry %q exceeds declared size", raw)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			w, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			written, copyErr := copyBuffered(w, io.LimitReader(tr, hdr.Size))
			closeErr := w.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if written != hdr.Size {
				return fmt.Errorf("short tar entry %q", raw)
			}
			total += written
		default:
			return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, raw)
		}
	}
}

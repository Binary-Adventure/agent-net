package xfer

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestTransferIDDeterministic(t *testing.T) {
	a := TransferID("abc", "receiver", "file.bin")
	if !ValidTid(a) {
		t.Fatalf("TransferID = %q, want 32 lowercase hex", a)
	}
	if a != TransferID("abc", "receiver", "file.bin") {
		t.Fatalf("TransferID not deterministic")
	}
	if a == TransferID("abc", "receiver2", "file.bin") {
		t.Fatalf("TransferID ignores receiver id")
	}
	if a == TransferID("abc", "receiver", "file2.bin") {
		t.Fatalf("TransferID ignores name")
	}
	if a == TransferID("abd", "receiver", "file.bin") {
		t.Fatalf("TransferID ignores content hash")
	}
}

func TestPackDirDeterministicAndExtract(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "dataset")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "b.bin"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p1 := filepath.Join(root, "p1.tar")
	p2 := filepath.Join(root, "p2.tar")
	if err := packDir(ctx, src, p1); err != nil {
		t.Fatalf("packDir 1: %v", err)
	}
	if err := packDir(ctx, src, p2); err != nil {
		t.Fatalf("packDir 2: %v", err)
	}
	h1, s1, err := hashFileCtx(ctx, p1)
	if err != nil {
		t.Fatal(err)
	}
	h2, s2, err := hashFileCtx(ctx, p2)
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 || s1 != s2 {
		t.Fatalf("packs differ: (%s,%d) vs (%s,%d)", h1, s1, h2, s2)
	}
	if t1, t2 := TransferID(h1, "r", "dataset"), TransferID(h2, "r", "dataset"); t1 != t2 {
		t.Fatalf("same directory packed twice gave different tid: %s vs %s", t1, t2)
	}

	out := filepath.Join(root, "out")
	if err := extractTar(ctx, p1, out, s1); err != nil {
		t.Fatalf("extractTar: %v", err)
	}
	for rel, want := range map[string]string{"a.txt": "alpha", "sub/b.bin": "0123456789"} {
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", rel, got, want)
		}
	}
}

func TestPackDirRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(target, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(src, "link.txt")); err != nil {
		t.Skipf("cannot create symlink on this system: %v", err)
	}
	dst := filepath.Join(root, "out.tar")
	if err := packDir(context.Background(), src, dst); err == nil {
		t.Fatalf("packDir accepted a symlink")
	}
}

func buildTar(t *testing.T, entries []struct {
	name     string
	typeflag byte
	body     string
	linkname string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
		}
		if e.typeflag == tar.TypeDir {
			hdr.Size = 0
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %q: %v", e.name, err)
		}
		if e.typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractTarRejectsUnsafeEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}
	}{
		{"dotdot", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{{name: "../escape.txt", typeflag: tar.TypeReg, body: "evil"}}},
		{"nested dotdot", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{{name: "sub/../../escape2.txt", typeflag: tar.TypeReg, body: "evil"}}},
		{"absolute", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{{name: "/abs.txt", typeflag: tar.TypeReg, body: "evil"}}},
		{"backslash", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{{name: `sub\escape.txt`, typeflag: tar.TypeReg, body: "evil"}}},
		{"symlink", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{{name: "link", typeflag: tar.TypeSymlink, linkname: "../outside"}}},
		{"hardlink", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{{name: "hard", typeflag: tar.TypeLink, linkname: "a.txt"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tarPath := filepath.Join(root, "bad.tar")
			if err := os.WriteFile(tarPath, buildTar(t, tc.entries), 0o600); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(root, "dest")
			if err := extractTar(context.Background(), tarPath, dest, 1<<20); err == nil {
				t.Fatalf("extractTar accepted %s", tc.name)
			}
			for _, escaped := range []string{
				filepath.Join(root, "escape.txt"),
				filepath.Join(root, "escape2.txt"),
				filepath.Join(dest, "abs.txt"),
				filepath.Join(dest, "hard"),
			} {
				if _, err := os.Lstat(escaped); !os.IsNotExist(err) {
					t.Fatalf("unsafe entry created %s (err=%v)", escaped, err)
				}
			}
		})
	}
}

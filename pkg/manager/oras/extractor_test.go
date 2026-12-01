package oras

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name     string
	typeflag byte
	mode     int64
	body     []byte
	linkname string
}

// buildTarGz は tarEntry のスライスを gzip圧縮した tar stream に変換する。
func buildTarGz(t *testing.T, entries []tarEntry) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
			if e.typeflag == tar.TypeDir {
				mode = 0o755
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Typeflag: e.typeflag,
			Linkname: e.linkname,
		}
		if e.typeflag == tar.TypeSymlink || e.typeflag == tar.TypeLink || e.typeflag == tar.TypeDir {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %q: %v", e.name, err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("write body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return &buf
}

func TestExtract_Success(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "kustomization.yaml", typeflag: tar.TypeReg, body: []byte("resources:\n- deployment.yaml\n")},
		{name: "deployment.yaml", typeflag: tar.TypeReg, body: []byte("kind: Deployment\n")},
		{name: "subdir/", typeflag: tar.TypeDir},
		{name: "subdir/inner.txt", typeflag: tar.TypeReg, body: []byte("hello")},
		{name: "link.yaml", typeflag: tar.TypeSymlink, linkname: "deployment.yaml"},
	})
	if err := Extract(r, dest); err != nil {
		t.Fatalf("Extract: unexpected error: %v", err)
	}

	cases := map[string]string{
		"kustomization.yaml": "resources:\n- deployment.yaml\n",
		"deployment.yaml":    "kind: Deployment\n",
		"subdir/inner.txt":   "hello",
	}
	for name, want := range cases {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}

	linkPath := filepath.Join(dest, "link.yaml")
	target, err := os.Readlink(linkPath)
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	if target != "deployment.yaml" {
		t.Errorf("link target: got %q, want deployment.yaml", target)
	}
}

func TestExtract_RejectsParentTraversal(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "../evil.txt", typeflag: tar.TypeReg, body: []byte("pwn")},
	})
	err := Extract(r, dest)
	if err == nil {
		t.Fatal("expected error for parent traversal, got nil")
	}
	if !strings.Contains(err.Error(), "zip slip") && !strings.Contains(err.Error(), "escapes dest") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsAbsolutePath(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "/etc/passwd", typeflag: tar.TypeReg, body: []byte("root:x:0:0")},
	})
	err := Extract(r, dest)
	if err == nil {
		t.Fatal("expected error for absolute path, got nil")
	}
	if !strings.Contains(err.Error(), "absolute") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsSymlinkEscape(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "link", typeflag: tar.TypeSymlink, linkname: "../../etc/passwd"},
	})
	err := Extract(r, dest)
	if err == nil {
		t.Fatal("expected error for escaping symlink, got nil")
	}
	if !strings.Contains(err.Error(), "escapes dest") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsAbsoluteSymlink(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
	})
	err := Extract(r, dest)
	if err == nil {
		t.Fatal("expected error for absolute symlink, got nil")
	}
	if !strings.Contains(err.Error(), "absolute link target") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsSizeLimit(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "big.txt", typeflag: tar.TypeReg, body: bytes.Repeat([]byte("a"), 100)},
	})
	err := ExtractWithLimits(r, dest, Limits{MaxTotalBytes: 10, MaxEntries: 100})
	if err == nil {
		t.Fatal("expected error for size limit, got nil")
	}
	if !strings.Contains(err.Error(), "size") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsEntryLimit(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "a.txt", typeflag: tar.TypeReg, body: []byte("a")},
		{name: "b.txt", typeflag: tar.TypeReg, body: []byte("b")},
		{name: "c.txt", typeflag: tar.TypeReg, body: []byte("c")},
	})
	err := ExtractWithLimits(r, dest, Limits{MaxTotalBytes: 1024, MaxEntries: 2})
	if err == nil {
		t.Fatal("expected error for entry limit, got nil")
	}
	if !strings.Contains(err.Error(), "entry count") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsCorruptGzip(t *testing.T) {
	dest := t.TempDir()
	err := Extract(strings.NewReader("not a gzip stream"), dest)
	if err == nil {
		t.Fatal("expected error for corrupt gzip, got nil")
	}
	if !strings.Contains(err.Error(), "gzip") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsUnsupportedType(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "fifo", typeflag: tar.TypeFifo},
	})
	err := Extract(r, dest)
	if err == nil {
		t.Fatal("expected error for unsupported type, got nil")
	}
	if !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_CreatesNestedDirs(t *testing.T) {
	dest := t.TempDir()
	r := buildTarGz(t, []tarEntry{
		{name: "a/b/c/file.txt", typeflag: tar.TypeReg, body: []byte("nested")},
	})
	if err := Extract(r, dest); err != nil {
		t.Fatalf("Extract: unexpected error: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "a", "b", "c", "file.txt"))
	if err != nil {
		t.Fatalf("read nested file: %v", err)
	}
	if string(got) != "nested" {
		t.Errorf("got %q, want %q", got, "nested")
	}
}

func TestDefaultLimits(t *testing.T) {
	l := DefaultLimits()
	if l.MaxTotalBytes != 1<<30 {
		t.Errorf("MaxTotalBytes: got %d, want %d", l.MaxTotalBytes, 1<<30)
	}
	if l.MaxEntries != 10000 {
		t.Errorf("MaxEntries: got %d, want %d", l.MaxEntries, 10000)
	}
}

// io.EOF が誤って捕捉されないよう sentinel チェック。
var _ = errors.Is

// newNestedDest は展開先 dest と、その親ディレクトリ parent を返す。
// 展開先の外 (parent) への書き込み・参照が起きていないことを検証するために使う。
func newNestedDest(t *testing.T) (parent, dest string) {
	t.Helper()
	parent = t.TempDir()
	dest = filepath.Join(parent, "dest")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatalf("mkdir dest: %v", err)
	}
	return parent, dest
}

// escapeChain は字句検査を通過しつつ、実体としては dest の親を指す symlink の組。
// dir/b -> ..   (= dest)
// dir/c -> b/.. (字句上は dir、実体は dest/..)
var escapeChain = []tarEntry{
	{name: "dir/", typeflag: tar.TypeDir},
	{name: "dir/b", typeflag: tar.TypeSymlink, linkname: ".."},
	{name: "dir/c", typeflag: tar.TypeSymlink, linkname: "b/.."},
}

func TestExtract_RejectsChainedSymlinkEscape_Write(t *testing.T) {
	parent, dest := newNestedDest(t)
	entries := append(append([]tarEntry{}, escapeChain...),
		tarEntry{name: "dir/c/evil", typeflag: tar.TypeReg, body: []byte("pwned")})

	err := Extract(buildTarGz(t, entries), dest)
	if err == nil {
		t.Fatal("expected error for chained symlink escape, got nil")
	}
	if _, statErr := os.Lstat(filepath.Join(parent, "evil")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("file was written outside dest (stat err = %v)", statErr)
	}
}

func TestExtract_RejectsChainedSymlinkEscape_Read(t *testing.T) {
	_, dest := newNestedDest(t)
	err := Extract(buildTarGz(t, escapeChain), dest)
	if err == nil {
		t.Fatal("expected error for symlink resolving outside dest, got nil")
	}
	if !strings.Contains(err.Error(), "escapes dest") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsOrderDependentSymlinkEscape(t *testing.T) {
	parent, dest := newNestedDest(t)
	if err := os.WriteFile(filepath.Join(parent, "secret"), []byte("secret"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	// 作成時点では c が存在しないので無害に見えるが、後続 entry で外を指すようになる。
	entries := append([]tarEntry{
		{name: "dir/", typeflag: tar.TypeDir},
		{name: "dir/a", typeflag: tar.TypeSymlink, linkname: "c/secret"},
	}, escapeChain[1:]...)

	err := Extract(buildTarGz(t, entries), dest)
	if err == nil {
		t.Fatal("expected error for order-dependent symlink escape, got nil")
	}
	if !strings.Contains(err.Error(), "escapes dest") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_RejectsHardlinkThroughEscapingSymlink(t *testing.T) {
	parent, dest := newNestedDest(t)
	secret := filepath.Join(parent, "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	entries := append(append([]tarEntry{}, escapeChain...),
		tarEntry{name: "dir/h", typeflag: tar.TypeLink, linkname: "c/secret"},
		// hardlink が成立していれば、同名の通常ファイルで外のファイルを上書きできてしまう。
		tarEntry{name: "dir/h", typeflag: tar.TypeReg, body: []byte("pwned")},
	)

	err := Extract(buildTarGz(t, entries), dest)
	if err == nil {
		t.Fatal("expected error for hardlink through escaping symlink, got nil")
	}
	got, readErr := os.ReadFile(secret)
	if readErr != nil {
		t.Fatalf("read secret: %v", readErr)
	}
	if string(got) != "secret" {
		t.Fatalf("file outside dest was modified: %q", got)
	}
	secretInfo, err := os.Stat(secret)
	if err != nil {
		t.Fatalf("stat secret: %v", err)
	}
	if hInfo, statErr := os.Lstat(filepath.Join(dest, "dir", "h")); statErr == nil && os.SameFile(secretInfo, hInfo) {
		t.Fatal("file outside dest was linked into dest")
	}
}

func TestExtract_RejectsDanglingSymlink(t *testing.T) {
	_, dest := newNestedDest(t)
	r := buildTarGz(t, []tarEntry{
		{name: "x", typeflag: tar.TypeSymlink, linkname: "missing"},
	})
	err := Extract(r, dest)
	if err == nil {
		t.Fatal("expected error for dangling symlink, got nil")
	}
	if !strings.Contains(err.Error(), "escapes dest") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestExtract_AllowsInTreeLinks(t *testing.T) {
	_, dest := newNestedDest(t)
	r := buildTarGz(t, []tarEntry{
		{name: "v1/", typeflag: tar.TypeDir},
		{name: "v1/values.yaml", typeflag: tar.TypeReg, body: []byte("key: value\n")},
		{name: "latest", typeflag: tar.TypeSymlink, linkname: "v1"},
		{name: "values.yaml", typeflag: tar.TypeSymlink, linkname: "latest/values.yaml"},
		{name: "copy.yaml", typeflag: tar.TypeLink, linkname: "v1/values.yaml"},
	})
	if err := Extract(r, dest); err != nil {
		t.Fatalf("Extract: unexpected error: %v", err)
	}
	for _, p := range []string{"values.yaml", "latest/values.yaml", "copy.yaml"} {
		got, err := os.ReadFile(filepath.Join(dest, p))
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if string(got) != "key: value\n" {
			t.Errorf("%s: unexpected content %q", p, got)
		}
	}
}

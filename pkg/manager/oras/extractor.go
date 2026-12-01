// Package oras はOCI registry (ORAS) からpullしたartifactを
// ローカルに展開し、helmfile / kustomize manager に委譲するための機能を提供します。
//
// このファイルでは pullした tar.gz artifact を安全にローカルディレクトリへ
// 展開する `Extract` を実装します。
package oras

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Limits は extract 時のリソース上限を表します。
// テストや統合テストから上書きできるよう構造体として公開しています。
type Limits struct {
	// MaxTotalBytes は展開後のファイル合計サイズの上限 (bytes) です。
	MaxTotalBytes int64
	// MaxEntries は tar entry 数の上限です。
	MaxEntries int
}

const (
	// defaultMaxTotalBytes は展開後合計サイズ上限 (1 GiB)。
	defaultMaxTotalBytes int64 = 1 << 30
	// defaultMaxEntries は entry 数上限。
	defaultMaxEntries = 10000
)

// DefaultLimits はデフォルトの上限を返します。
func DefaultLimits() Limits {
	return Limits{
		MaxTotalBytes: defaultMaxTotalBytes,
		MaxEntries:    defaultMaxEntries,
	}
}

// Extract は gzip+tar stream を destDir に展開します。
// destDir は呼び出し前に作成済みである必要があります。
//
// 以下の不正な entry を拒否します:
//   - 絶対パス
//   - `..` を含む親ディレクトリ参照 (zip slip)
//   - destDir 配下を脱出する symlink / hardlink
//     (途中の symlink を辿った実体で判定し、destDir 内で解決できない symlink も拒否する)
//   - 上限を超える合計サイズ / entry 数
//   - サポート外の type (char/block/fifo 等)
//
// ファイルシステムへの書き込みはすべて os.Root 経由で行い、
// 展開途中に作られた symlink を辿って destDir の外へ書き込むことはできません。
func Extract(r io.Reader, destDir string) error {
	return ExtractWithLimits(r, destDir, DefaultLimits())
}

// ExtractWithLimits は Extract の上限差し替え版です。
func ExtractWithLimits(r io.Reader, destDir string, limits Limits) error {
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return fmt.Errorf("oras extract: resolve destDir: %w", err)
	}

	root, err := os.OpenRoot(absDest)
	if err != nil {
		return fmt.Errorf("oras extract: open destDir: %w", err)
	}
	defer func() { _ = root.Close() }()

	gzr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("oras extract: gzip reader: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)

	var (
		entries    int
		totalBytes int64
	)

	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("oras extract: tar next: %w", err)
		}

		entries++
		if entries > limits.MaxEntries {
			return fmt.Errorf("oras extract: entry count exceeds limit (%d)", limits.MaxEntries)
		}

		targetPath, err := safeJoin(absDest, header.Name)
		if err != nil {
			return fmt.Errorf("oras extract: %q: %w", header.Name, err)
		}
		// os.Root の操作には destDir からの相対パスを渡す。
		relPath, err := filepath.Rel(absDest, targetPath)
		if err != nil {
			return fmt.Errorf("oras extract: %q: relative path: %w", header.Name, err)
		}

		mode := header.FileInfo().Mode()

		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(relPath, 0o755); err != nil {
				return fmt.Errorf("oras extract: mkdir %q: %w", targetPath, err)
			}

		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(relPath), 0o755); err != nil {
				return fmt.Errorf("oras extract: mkdir parent of %q: %w", targetPath, err)
			}

			remaining := max(limits.MaxTotalBytes-totalBytes, 0)
			// 上限+1まで読んで超過を検知する。
			limitedReader := io.LimitReader(tr, remaining+1)

			f, err := root.OpenFile(relPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
			if err != nil {
				return fmt.Errorf("oras extract: open %q: %w", targetPath, err)
			}

			n, copyErr := io.Copy(f, limitedReader)
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("oras extract: write %q: %w", targetPath, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("oras extract: close %q: %w", targetPath, closeErr)
			}
			totalBytes += n
			if totalBytes > limits.MaxTotalBytes {
				return fmt.Errorf("oras extract: total size exceeds limit (%d bytes)", limits.MaxTotalBytes)
			}

		case tar.TypeSymlink, tar.TypeLink:
			// link target が destDir 配下を指すか字句的に検証する。
			// 相対pathは header の親ディレクトリ基準で解決する。
			// 途中の symlink を辿った実体での検証は、os.Root による操作と
			// 展開完了後の verifySymlinks が担う。
			linkname := header.Linkname
			if filepath.IsAbs(linkname) {
				return fmt.Errorf("oras extract: %q: absolute link target %q is not allowed", header.Name, linkname)
			}
			resolved, err := ensureWithin(absDest, filepath.Join(filepath.Dir(targetPath), linkname))
			if err != nil {
				return fmt.Errorf("oras extract: %q: link target escapes dest: %w", header.Name, err)
			}

			if err := root.MkdirAll(filepath.Dir(relPath), 0o755); err != nil {
				return fmt.Errorf("oras extract: mkdir parent of %q: %w", targetPath, err)
			}
			if header.Typeflag == tar.TypeSymlink {
				if err := root.Symlink(linkname, relPath); err != nil {
					return fmt.Errorf("oras extract: symlink %q: %w", targetPath, err)
				}
			} else {
				relResolved, err := filepath.Rel(absDest, resolved)
				if err != nil {
					return fmt.Errorf("oras extract: %q: relative link target: %w", header.Name, err)
				}
				if err := root.Link(relResolved, relPath); err != nil {
					return fmt.Errorf("oras extract: hardlink %q: %w", targetPath, err)
				}
			}

		default:
			return fmt.Errorf("oras extract: %q: unsupported tar entry type %q", header.Name, string(header.Typeflag))
		}
	}

	return verifySymlinks(root, absDest)
}

// verifySymlinks は展開済みの全 symlink が destDir 内で解決できることを検証します。
//
// entry 単位の字句検査では、他の symlink を経由した脱出 (例: dir/b -> .., dir/c -> b/..) や、
// 後続 entry によって作成時とは異なる先を指すようになる symlink を検出できません。
// 展開物は helmfile / kustomize が通常の os API で読むため、外を指す symlink が残ると
// ホスト上の任意ファイルを読ませられます。そこで展開完了後の最終状態に対して、
// os.Root 内で実際に解決できるか (脱出しないか・dangling でないか) を確認します。
func verifySymlinks(root *os.Root, absDest string) error {
	return filepath.WalkDir(absDest, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("oras extract: walk %q: %w", path, err)
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(absDest, path)
		if err != nil {
			return fmt.Errorf("oras extract: %q: relative path: %w", path, err)
		}
		if _, err := root.Stat(rel); err != nil {
			return fmt.Errorf("oras extract: %q: link target escapes dest or does not exist: %w", rel, err)
		}
		return nil
	})
}

// safeJoin は entry name を destDir に結合し、配下を脱出していないことを検証します。
func safeJoin(absDest, name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("empty entry name")
	}
	if filepath.IsAbs(name) || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("absolute path is not allowed")
	}
	cleaned := filepath.Clean(name)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes dest (zip slip)")
	}

	joined := filepath.Join(absDest, cleaned)
	return ensureWithin(absDest, joined)
}

// ensureWithin は target が absDest 配下にあることを検証します。
func ensureWithin(absDest, target string) (string, error) {
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve target: %w", err)
	}
	rel, err := filepath.Rel(absDest, absTarget)
	if err != nil {
		return "", fmt.Errorf("relative path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes dest")
	}
	return absTarget, nil
}

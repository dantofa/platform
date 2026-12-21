package component

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// copyFollowingLinks copies the tree at src to dst, resolving every symlink to
// what it points at. visited holds the resolved directories on the current path,
// so a link cycle is an error rather than an endless copy.
func copyFollowingLinks(src, dst string, visited map[string]bool) error {
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	if visited[real] {
		return fmt.Errorf("symlink cycle at %s", src)
	}
	visited[real] = true
	defer delete(visited, real)

	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		info, err := os.Stat(from) // follows links
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			if err := copyFollowingLinks(from, to, visited); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFile(from, to); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	// 0644 whatever the source mode: Nix store files are read-only, and the
	// staged copy is removed after the push.
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

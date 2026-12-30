package apptemplate

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const (
	defaultRepo = "superfly/templates"
	defaultRef  = "main"
)

// IsID reports whether ref names a template by its ID rather than a folder.
func IsID(ref string) bool {
	if info, err := os.Stat(ref); err == nil && info.IsDir() {
		return false
	}
	return idPattern.MatchString(ref)
}

// Download fetches the template folder id from the templates repo into a new
// folder under dir, named id, and returns its path. FLY_TEMPLATES_REPO and
// FLY_TEMPLATES_REF choose another repo or branch.
func Download(ctx context.Context, id, dir string) (string, error) {
	repo, ref := os.Getenv("FLY_TEMPLATES_REPO"), os.Getenv("FLY_TEMPLATES_REF")
	if repo == "" {
		repo = defaultRepo
	}
	if ref == "" {
		ref = defaultRef
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://github.com/%s/archive/%s.tar.gz", repo, ref), nil)
	if err != nil {
		return "", err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading %s@%s: %w", repo, ref, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading %s@%s: GitHub answered %s", repo, ref, resp.Status)
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(dir, id)
	found := false
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		_, rest, ok := strings.Cut(hdr.Name, "/")
		if !ok {
			continue
		}
		inner, ok := strings.CutPrefix(rest, id+"/")
		if !ok || inner == "" {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(inner))
		if !strings.HasPrefix(target, dest+string(os.PathSeparator)) {
			return "", fmt.Errorf("the archive holds an unsafe path %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o755|0o600)
			if err != nil {
				return "", err
			}
			if _, err := io.Copy(f, io.LimitReader(tr, 64<<20)); err != nil {
				f.Close()
				return "", err
			}
			if err := f.Close(); err != nil {
				return "", err
			}
			found = true
		}
	}
	if !found {
		return "", fmt.Errorf("%s@%s has no template %q", repo, ref, id)
	}

	return dest, nil
}

// CopyDir copies the folder src to dst, skipping dotfiles.
func CopyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if rel != "." && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		return os.WriteFile(target, data, info.Mode().Perm()|0o600)
	})
}

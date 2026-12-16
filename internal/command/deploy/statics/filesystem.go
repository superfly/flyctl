package statics

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/superfly/flyctl/terminal"
)

const uploadIDKey = "fly-statics-upload"

// Each PUT gets its own counter. The SDK makes its HTTP attempts serially.
// A conflict on the first attempt stops workers without a readback.
type putAttempts struct {
	s3.HTTPClient
	count int
}

func (a *putAttempts) Do(req *http.Request) (*http.Response, error) {
	a.count++
	return a.HTTPClient.Do(req)
}

// Upload a directory to the tigris bucket with the given prefix `dest`.
func (deployer *DeployerState) uploadDirectory(ctx context.Context, dest, localPath string, localRoot *os.Root, files []string) error {
	// Recursively upload the directory to the bucket.
	workQueue := make(chan string, len(files))
	for _, file := range files {
		workQueue <- file
	}
	close(workQueue)

	waitForWorkers := spawnWorkers(ctx, 5, func(ctx context.Context) error {
		for file := range workQueue {
			if err := ctx.Err(); err != nil {
				return err
			}
			reader, mimeType, err := openUploadFile(localRoot, localPath, file)
			if err != nil {
				return err
			}

			if runtime.GOOS == "windows" {
				file = strings.ReplaceAll(file, "\\", "/")
			}

			terminal.Debugf("Uploading to %s\n", path.Join(dest, file))

			// A retry after a lost response can hit our own create-only
			// write. A fresh marker distinguishes it from a conflicting file.
			uploadID := rand.Text()
			var attempts putAttempts
			_, err = deployer.s3.PutObject(ctx, &s3.PutObjectInput{
				Bucket:      &deployer.bucket,
				Key:         new(path.Join(dest, file)),
				Body:        reader,
				ContentType: &mimeType,
				IfNoneMatch: new("*"),
				Metadata:    map[string]string{uploadIDKey: uploadID},
			}, func(o *s3.Options) {
				attempts.HTTPClient = o.HTTPClient
				o.HTTPClient = &attempts
			})
			if closeErr := reader.Close(); closeErr != nil {
				terminal.Debugf("failed to close file %s: %v", file, closeErr)
			}
			if err != nil {
				loc := location{deployer.s3, deployer.bucket, dest}
				if attempts.count > 1 && loc.confirmUpload(ctx, err, localRoot, localPath, file, uploadID) {
					continue
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}

				return fmt.Errorf("failed to upload static file %q: %w", file, err)
			}
		}

		return nil
	})

	return waitForWorkers()
}

// A retry that finds our own write must still match its headers and bytes.
func (loc location) confirmUpload(ctx context.Context, err error, root *os.Root, localPath, file, uploadID string) bool {
	var response interface{ HTTPStatusCode() int }
	if ctx.Err() != nil || !errors.As(err, &response) || response.HTTPStatusCode() != http.StatusPreconditionFailed {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	return loc.compareFile(checkCtx, root, localPath, file, fileIdentity{uploadID: uploadID}) == nil
}

// Use identical file checks and MIME detection for comparison and upload.
func openUploadFile(root *os.Root, localPath, file string) (*os.File, string, error) {
	reader, err := openStaticFile(root, file)
	if err != nil {
		return nil, "", err
	}
	info, err := reader.Stat()
	if err != nil {
		_ = reader.Close()

		return nil, "", err
	}
	if !info.Mode().IsRegular() {
		_ = reader.Close()

		return nil, "", fmt.Errorf("static path %q is not a regular file", filepath.Join(localPath, file))
	}
	if typ := mime.TypeByExtension(filepath.Ext(file)); typ != "" {
		return reader, typ, nil
	}
	var buf [512]byte
	_, err = reader.Read(buf[:])
	if err != nil && err != io.EOF {
		_ = reader.Close()

		return nil, "", fmt.Errorf("failed to read static file %s: %w", file, err)
	}
	if _, err := reader.Seek(0, 0); err != nil {
		_ = reader.Close()

		return nil, "", fmt.Errorf("failed to seek static file %s: %w", file, err)
	}

	return reader, http.DetectContentType(buf[:]), nil
}

func openStaticFiles(ctx context.Context, localPath string) (*os.Root, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	projectRoot, err := os.OpenRoot(".")
	if err != nil {
		return nil, nil, err
	}
	defer projectRoot.Close()

	cleanPath := filepath.Clean(localPath)
	if cleanPath == "" || filepath.IsAbs(cleanPath) {
		return nil, nil, fmt.Errorf("invalid static path %q", localPath)
	}
	var current string
	if cleanPath != "." {
		for _, part := range strings.Split(filepath.ToSlash(cleanPath), "/") {
			if part == "" || part == "." || part == ".." {
				return nil, nil, fmt.Errorf("invalid static path %q", localPath)
			}
			current = path.Join(current, part)
			info, err := projectRoot.Lstat(current)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid static path %q: %w", localPath, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, nil, fmt.Errorf("static path %q includes a symbolic link", localPath)
			}
		}
	}

	rootInfo, err := projectRoot.Lstat(cleanPath)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid static path %q: %w", localPath, err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("static path %q is a symbolic link", localPath)
	}
	if !rootInfo.IsDir() {
		return nil, nil, fmt.Errorf("static path %q is not a directory", localPath)
	}

	localRoot, err := projectRoot.OpenRoot(cleanPath)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid static path %q: %w", localPath, err)
	}

	var files []string
	err = fs.WalkDir(localRoot.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("static path %q is a symbolic link", filepath.Join(localPath, name))
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("static path %q is not a regular file", filepath.Join(localPath, name))
		}
		// Discover unreadable files in any directory before the first PUT.
		// Reopen and validate again at upload time in case a file changed.
		f, _, err := openUploadFile(localRoot, localPath, name)
		if err != nil {
			return fmt.Errorf("cannot read static file %q: %w", filepath.Join(localPath, name), err)
		}
		if err := f.Close(); err != nil {
			return err
		}
		files = append(files, name)

		return nil
	})
	if err != nil {
		_ = localRoot.Close()

		return nil, nil, err
	}

	return localRoot, files, nil
}

package statics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/superfly/fly-go"
	"golang.org/x/sync/errgroup"
)

// Moves and config edits can reorder slots, so match by URL prefix.
// Older clients may still clear legacy numeric roots.
func (deployer *DeployerState) previousPath(previous []*fly.Static, route string) string {
	if route == "" {
		return ""
	}
	var dest string
	for _, st := range previous {
		if st == nil || st.UrlPrefix != route {
			continue
		}
		slot, ok := strings.CutPrefix(st.GuestPath, "/fly-statics/"+deployer.app.Name+"/")
		if st.TigrisBucket != deployer.bucket || !ok || !managedSlot.MatchString(slot) || !strings.Contains(slot, "-") {
			return ""
		}
		if dest != "" && dest != st.GuestPath[1:] {
			return ""
		}
		dest = st.GuestPath[1:]
	}

	return dest
}

var errChanged = errors.New("static files differ")

// Return the listing digest only if the entire directory matches. ETags
// detect changes between requests, but are not necessarily content hashes.
func (loc location) matchDirectory(ctx context.Context, root *os.Root, localPath string, files []string) string {
	// WalkDir visits subdirectories before some adjacent files. S3 lists
	// full keys in byte order. Only open names from the validated local walk.
	slices.Sort(files)
	tags := make([]string, 0, len(files))
	digest, err := loc.walkFiles(ctx, func(objects []types.Object) error {
		for _, obj := range objects {
			i := len(tags)
			if i == len(files) || *obj.Key != loc.prefix+files[i] {
				return errChanged
			}
			if obj.Size != nil {
				info, err := root.Lstat(files[i])
				if err != nil || !info.Mode().IsRegular() || info.Size() != *obj.Size {
					return errChanged
				}
			}
			tags = append(tags, *obj.ETag)
		}

		return nil
	})
	if err != nil || len(tags) != len(files) {
		return ""
	}
	group, workerCtx := errgroup.WithContext(ctx)
	group.SetLimit(5)
	for i, file := range files {
		if workerCtx.Err() != nil {
			break
		}
		group.Go(func() error {
			reader, typ, err := openUploadFile(root, localPath, file)
			if err != nil {
				return err
			}
			defer reader.Close()
			_, err = loc.compareFile(workerCtx, file, reader, typ, fileIdentity{etag: tags[i]})

			return err
		})
	}
	if group.Wait() != nil || ctx.Err() != nil {
		return ""
	}

	return digest
}

// Match a listed file by ETag or a retried PUT by its per-file upload ID.
// In both cases also verify the serving headers and the actual bytes.
type fileIdentity struct {
	etag, uploadID string
}

func (loc location) compareFile(ctx context.Context, file string, reader io.Reader, typ string, want fileIdentity) (*string, error) {
	remote, err := loc.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &loc.bucket, Key: new(loc.prefix + file)})
	if err != nil {
		return nil, err
	}
	defer remote.Body.Close()
	if remote.ETag == nil || *remote.ETag == "" || (want.etag != "" && *remote.ETag != want.etag) ||
		(want.uploadID != "" && remote.Metadata[uploadIDKey] != want.uploadID) ||
		remote.ContentType == nil || *remote.ContentType != typ ||
		remote.ContentEncoding != nil || remote.ContentDisposition != nil || remote.ContentLanguage != nil ||
		remote.CacheControl != nil || remote.ExpiresString != nil || remote.Expiration != nil || remote.WebsiteRedirectLocation != nil {
		return nil, errChanged
	}
	localHash, remoteHash := sha256.New(), sha256.New()
	n, err := io.Copy(localHash, reader)
	if err != nil {
		return nil, err
	}
	size, err := io.Copy(remoteHash, io.LimitReader(remote.Body, n+1))
	if err != nil {
		return nil, err
	}
	if size != n || !bytes.Equal(localHash.Sum(nil), remoteHash.Sum(nil)) {
		return nil, errChanged
	}

	return remote.ETag, nil
}

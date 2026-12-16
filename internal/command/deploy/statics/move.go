package statics

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/uiex"
)

// Both legacy numeric releases and fresh upload paths can be in use.
var managedSlot = regexp.MustCompile("^[0-9]+(-[A-Z2-7]{26,})?/(0|[1-9][0-9]*)/$")

type BucketMove struct {
	bucket, auth string
	slots        map[string][]*fly.Static
}

// PlanMove limits cross-organization copies to public statics actually
// referenced by Machines. Never copy unrelated files or archived releases.
func PlanMove(bucket *gql.StaticsAddOn, appName string, machines []*fly.Machine) (*BucketMove, error) {
	name, auth, err := bucketMetadata(bucket)
	if err != nil {
		return nil, err
	}
	move := &BucketMove{bucket: name, auth: auth, slots: map[string][]*fly.Static{}}
	for _, m := range machines {
		for _, st := range m.Config.Statics {
			if st == nil {
				return nil, fmt.Errorf("missing static config on Machine %s", m.ID)
			}
			if st.TigrisBucket != name {
				continue
			}
			slot, ok := strings.CutPrefix(st.GuestPath, "/fly-statics/"+appName+"/")
			if !ok || !managedSlot.MatchString(slot) {
				return nil, fmt.Errorf("unrecognized statics path %q on Machine %s", st.GuestPath, m.ID)
			}
			prefix := st.GuestPath[1:]
			move.slots[prefix] = append(move.slots[prefix], st)
		}
	}
	if len(move.slots) == 0 {
		return nil, nil
	}

	return move, nil
}

func (move *BucketMove) Copy(ctx context.Context, prevOrg *uiex.Organization, app *flaps.App, targetOrg *uiex.Organization, releaseVersion int) error {
	appConfig, err := appconfig.FromRemoteApp(ctx, app.Name)
	if err != nil {
		return err
	}
	src, err := s3ClientWithAuth(ctx, move.auth, prevOrg)
	if err != nil {
		return err
	}
	deployer := Deployer(appConfig, app, targetOrg, releaseVersion)
	if err := deployer.Configure(ctx); err != nil {
		return err
	}

	return move.copySlots(ctx, src, deployer)
}

func (move *BucketMove) copySlots(ctx context.Context, src *s3.Client, dst *DeployerState) error {
	if dst.bucket == move.bucket {
		return fmt.Errorf("source and destination statics bucket are the same")
	}
	root, err := dst.freshRoot(ctx)
	if err != nil {
		return err
	}
	paths := map[string]string{}
	var checks []func() error
	for prefix := range move.slots {
		target := fmt.Sprintf("%s%d/", root, len(paths))
		check, err := transferFiles(ctx, location{src, move.bucket, prefix}, location{dst.s3, dst.bucket, target})
		if err != nil {
			return err
		}
		checks = append(checks, check)
		paths[prefix] = target
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Change no Machine config until every slot has been verified. Keep the
	// source even after a successful move: a clone may still use the old config.
	for prefix, statics := range move.slots {
		for _, st := range statics {
			st.TigrisBucket = dst.bucket
			st.GuestPath = "/" + paths[prefix]
		}
	}

	return nil
}

type location struct {
	client         *s3.Client
	bucket, prefix string
}

// Walk in listing order, remembering only a digest of relative keys and ETags.
func (loc location) walkFiles(ctx context.Context, visit func([]types.Object) error) (string, error) {
	digest := sha256.New()
	var token, last string
	paginator := s3.NewListObjectsV2Paginator(loc.client, &s3.ListObjectsV2Input{Bucket: &loc.bucket, Prefix: &loc.prefix})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return "", err
		}
		if len(page.CommonPrefixes) != 0 || page.IsTruncated == nil {
			return "", fmt.Errorf("incomplete listing of %s", loc.bucket)
		}
		// Push can publish an empty directory. Distinguish a complete,
		// empty listing from truncated pages that fail to make progress.
		if (page.KeyCount != nil && int(*page.KeyCount) != len(page.Contents)) || (*page.IsTruncated && len(page.Contents) == 0) {
			return "", fmt.Errorf("invalid page listing %s", loc.bucket)
		}
		if *page.IsTruncated {
			if page.NextContinuationToken == nil || *page.NextContinuationToken == "" || *page.NextContinuationToken == token {
				return "", fmt.Errorf("invalid continuation token for %s", loc.bucket)
			}
			token = *page.NextContinuationToken
		}
		for _, obj := range page.Contents {
			if obj.Key == nil || *obj.Key <= last {
				return "", fmt.Errorf("invalid statics listing for %s", loc.bucket)
			}
			last = *obj.Key
			suffix, ok := strings.CutPrefix(last, loc.prefix)
			if !ok || suffix == "." || !fs.ValidPath(suffix) {
				return "", fmt.Errorf("unexpected statics key %q", last)
			}
			if obj.ETag == nil || *obj.ETag == "" {
				return "", fmt.Errorf("missing ETag for %s", *obj.Key)
			}
			fmt.Fprintf(digest, "%q %q\n", suffix, *obj.ETag)
		}
		if visit != nil {
			if err := visit(page.Contents); err != nil {
				return "", err
			}
		}
	}

	return string(digest.Sum(nil)), ctx.Err()
}

func transferFiles(ctx context.Context, src, dst location) (func() error, error) {
	// Source and destination ETags may differ. Record the ETag returned by
	// each PUT in listing order, using at most one page of results.
	target := sha256.New()
	source, err := src.walkFiles(ctx, func(objects []types.Object) error {
		// Close the queue before starting workers. No producer can get stuck
		// sending if all workers fail, and listing cannot outlive the workers.
		jobs := make(chan int, len(objects))
		for i := range objects {
			jobs <- i
		}
		close(jobs)
		etags := make([]string, len(objects))
		wait := spawnWorkers(ctx, 5, func(ctx context.Context) error {
			for i := range jobs {
				tag, err := copyObject(ctx, src, dst, objects[i])
				if err != nil {
					return err
				}
				etags[i] = tag
			}

			return nil
		})
		if err := wait(); err != nil {
			return err
		}
		for i, obj := range objects {
			fmt.Fprintf(target, "%q %q\n", strings.TrimPrefix(*obj.Key, src.prefix), etags[i])
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return func() error {
		for _, check := range []struct {
			location
			digest string
		}{{src, source}, {dst, string(target.Sum(nil))}} {
			got, err := check.walkFiles(ctx, nil)
			if err != nil {
				return err
			}
			if got != check.digest {
				return fmt.Errorf("statics bucket %s changed during the move", check.bucket)
			}
		}

		return nil
	}, nil
}

func copyObject(ctx context.Context, src, dst location, obj types.Object) (string, error) {
	reader, err := src.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &src.bucket, Key: obj.Key})
	if err != nil {
		return "", err
	}
	defer reader.Body.Close()
	if reader.ETag == nil || *reader.ETag != *obj.ETag {
		return "", fmt.Errorf("ETag changed while copying %s", *obj.Key)
	}

	// The SDK hashes the payload for the HTTP hop to tokenizer and needs
	// to rewind it for signing and retries. Bound memory even for large files.
	file, err := os.CreateTemp("", "fly-statics-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	n, err := io.Copy(file, reader.Body)
	if err != nil {
		return "", err
	}
	if obj.Size != nil && n != *obj.Size {
		return "", fmt.Errorf("size changed while copying %s", *obj.Key)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	result, err := dst.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        &dst.bucket,
		Key:           new(dst.prefix + strings.TrimPrefix(*obj.Key, src.prefix)),
		Body:          file,
		ContentLength: &n,
		ContentType:   reader.ContentType,
		IfNoneMatch:   new("*"),
	})

	if err != nil {
		return "", err
	}
	if result.ETag == nil || *result.ETag == "" {
		return "", fmt.Errorf("missing ETag after copying %s", *obj.Key)
	}

	return *result.ETag, nil
}

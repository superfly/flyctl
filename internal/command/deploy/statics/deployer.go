package statics

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/samber/lo"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
)

const (
	tigrisHostname = "fly.storage.tigris.dev"
	// This URL is intentionally HTTP.
	// This connection can not be HTTPS, because we're injecting authentication headers into the requests
	// via tokenizer. The connection is still secure, though, because the connection *to* tokenizer is over HTTPS,
	// and tokenizer will forward requests upstream with HTTPS.
	tigrisUrl = "http://" + tigrisHostname

	tokenizerUrl     = "https://tokenizer.fly.io"
	tokenizerSealKey = "3afdb665d93f741adc98a6cfecb36f1e02403a095e8efa921fd2321857011f42"

	staticsMetaKeyAppId      = "fly-statics-app-id"
	staticsMetaTokenizedAuth = "fly-statics-tokenized-auth"
	staticsMetaBucketName    = "fly-statics-bucket-name"
)

// TODO(allison): Make sure that UI delete/move app operations take this into account.

type DeployerState struct {
	// State that's pulled from the larger machines deployment
	app            *flaps.App
	org            *uiex.Organization
	appConfig      *appconfig.Config
	releaseVersion int

	// State specific to the statics deployment
	s3              *s3.Client
	bucket          string
	originalStatics []appconfig.Static
}

func Deployer(appConfig *appconfig.Config, app *flaps.App, org *uiex.Organization, releaseVersion int) *DeployerState {
	return &DeployerState{
		app:            app,
		appConfig:      appConfig,
		org:            org,
		releaseVersion: releaseVersion,
	}
}

func StaticIsCandidateForTigrisPush(static appconfig.Static) bool {
	if static.TigrisBucket != "" {
		// If this is already mapped to a tigris bucket, that means the user is directly
		// controlling the bucket, and therefore we should not touch it or push anything to it.
		return false
	}
	if len(static.GuestPath) == 0 {
		return false
	}
	// TODO(allison): Extract statics from the docker image?
	if static.GuestPath[0] == '/' {
		// This is an absolute path. We should not modify this, as this path
		// is going to be relative to the root of the docker image.
		return false
	}
	// Now we know that we have a relative path, and that we're not already using a tigris bucket.
	// We can push this to the bucket.

	return true
}

// Configure create the tigris bucket if not created, and sets up internal state on the deployer.
func (deployer *DeployerState) Configure(ctx context.Context) error {

	tokenizedAuth, err := deployer.ensureBucketCreated(ctx)
	if err != nil {
		return err
	}

	// NOTE: This statics definition in the release sent to our API
	//       should be correct and unmodified. *But*, because we're
	//       modifying the app config in-place to ensure we don't have
	//       double definitions for the static (both tigris & from local),
	//       we'll pull an incorrect config if we grab it from machines.
	//
	// TODO(allison): We can probably solve this by sending the full statics config
	//                to each machine as metadata and resynthesizing it during config save.
	deployer.originalStatics = deployer.appConfig.Statics
	deployer.appConfig.Statics = lo.Filter(deployer.appConfig.Statics, func(static appconfig.Static, _ int) bool {
		return !StaticIsCandidateForTigrisPush(static)
	})

	deployer.s3, err = s3ClientWithAuth(ctx, tokenizedAuth, deployer.org)
	if err != nil {
		return err
	}

	return nil
}

// A release number can be reused. Never clear a prefix or reclaim it after
// rollout: even a failed deploy or a delayed clone can still serve those files.
func (deployer *DeployerState) freshRoot(ctx context.Context) (string, error) {
	prefix := fmt.Sprintf("fly-statics/%s/%d-%s/", deployer.app.Name, deployer.releaseVersion, rand.Text())
	existing, err := deployer.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: &deployer.bucket, Prefix: &prefix, MaxKeys: new(int32(1)),
	})
	if err != nil {
		return "", err
	}
	if existing.IsTruncated == nil || *existing.IsTruncated || len(existing.Contents) != 0 || len(existing.CommonPrefixes) != 0 {
		return "", fmt.Errorf("cannot confirm statics path %s is empty", prefix)
	}
	fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Uploading statics to %s/%s. Previous and partial uploads may remain public and incur storage charges.\n", deployer.bucket, prefix)

	return prefix, nil
}

// Push statics to the tigris bucket.
func (deployer *DeployerState) Push(ctx context.Context, previous ...*fly.Static) error {
	type staticUpload struct {
		static appconfig.Static
		dest   string
		digest string
		root   *os.Root
		files  []string
	}

	var uploads []staticUpload
	defer func() {
		for _, upload := range uploads {
			_ = upload.root.Close()
		}
	}()
	for _, static := range deployer.originalStatics {
		if !StaticIsCandidateForTigrisPush(static) {
			continue
		}
		root, files, err := openStaticFiles(ctx, static.GuestPath)
		if err != nil {
			return err
		}
		uploads = append(uploads, staticUpload{
			static: static,
			root:   root,
			files:  files,
		})
	}
	// Reuse is optional. Limit the extra reads across the entire deployment
	// and fall back to an isolated upload on any mismatch or read failure.
	compareCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for i := range uploads {
		u := &uploads[i]
		u.dest = deployer.previousPath(previous, u.static.UrlPrefix)
		if u.dest != "" {
			loc := location{deployer.s3, deployer.bucket, u.dest}
			u.digest = loc.matchDirectory(compareCtx, u.root, u.static.GuestPath, u.files)
		}
	}

	var prefix string
	upload := func(i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if prefix == "" {
			var err error
			prefix, err = deployer.freshRoot(ctx)
			if err != nil {
				return err
			}
		}
		u := &uploads[i]
		u.dest = fmt.Sprintf("%s%d/", prefix, i)

		return deployer.uploadDirectory(ctx, u.dest, u.static.GuestPath, u.root, u.files)
	}
	for i, u := range uploads {
		if u.digest != "" {
			continue
		}
		if err := upload(i); err != nil {
			return err
		}
	}

	// Recheck all reused paths after the last upload. A failed check
	// removes that candidate, so each extra pass has fewer paths to check.
	checkCtx, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	for {
		uploaded := false
		for i, u := range uploads {
			if u.digest == "" {
				continue
			}
			loc := location{deployer.s3, deployer.bucket, u.dest}
			if digest, err := loc.walkFiles(checkCtx, nil); err == nil && digest == u.digest {
				continue
			}
			if err := upload(i); err != nil {
				return err
			}
			uploads[i].digest = ""
			uploaded = true
		}
		if !uploaded {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, upload := range uploads {
		static := upload.static
		if upload.digest != "" {
			fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Reusing unchanged statics for %s\n", static.UrlPrefix)
		}
		static.GuestPath = "/" + upload.dest
		static.TigrisBucket = deployer.bucket
		deployer.appConfig.Statics = append(deployer.appConfig.Statics, static)
	}

	return nil
}

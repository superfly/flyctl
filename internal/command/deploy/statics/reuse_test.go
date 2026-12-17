package statics

import (
	"context"
	"mime"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
)

func TestPushReusesUnchangedDirectories(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("public/a", 0700))
	require.NoError(t, os.Mkdir("other", 0700))
	// WalkDir visits a/data before a.js, unlike a flat object listing.
	for _, file := range []string{"public/a/data", "public/a.js", "other/file.js"} {
		require.NoError(t, os.WriteFile(file, []byte("old"), 0600))
	}
	fake, client := newFakeS3(t, map[string]string{})
	fake.pageSize = 1
	a := appconfig.Static{GuestPath: "public", UrlPrefix: "/a"}
	b := appconfig.Static{GuestPath: "other", UrlPrefix: "/b"}
	explicit := appconfig.Static{TigrisBucket: "elsewhere", GuestPath: "/files", UrlPrefix: "/explicit"}
	d := &DeployerState{
		app: &flaps.App{Name: "app"}, s3: client, bucket: "assets", releaseVersion: 1,
		appConfig: &appconfig.Config{}, originalStatics: []appconfig.Static{a, b},
	}
	require.NoError(t, d.Push(moveContext(t)))
	first := d.appConfig.Statics
	require.Len(t, fake.keys(), 3)
	previous := []*fly.Static{
		{GuestPath: first[0].GuestPath, UrlPrefix: "/a", TigrisBucket: "assets"},
		{GuestPath: first[1].GuestPath, UrlPrefix: "/b", TigrisBucket: "assets"},
	}
	previous = append(previous, previous[0])
	a.IndexDocument = "index.html"
	d.originalStatics = []appconfig.Static{b, explicit, a}
	d.releaseVersion++
	d.appConfig = &appconfig.Config{Statics: []appconfig.Static{explicit}}
	// Reorder the routes and change just /b. Failed uploads cannot publish
	// either path, and a retry must leave every old object in place.
	require.NoError(t, os.WriteFile("other/file.js", []byte("new"), 0600))
	fake.rejectKey = "*"
	require.ErrorContains(t, d.Push(moveContext(t), previous...), "PutObject")
	require.Equal(t, []appconfig.Static{explicit}, d.appConfig.Statics)
	fake.rejectKey = ""
	require.NoError(t, d.Push(moveContext(t), previous...))
	require.Len(t, fake.keys(), 4)
	require.Len(t, d.appConfig.Statics, 3)
	next := d.appConfig.Statics
	require.Equal(t, explicit, next[0])
	require.NotEqual(t, first[1].GuestPath, next[1].GuestPath)
	require.Equal(t, "old", fake.objects["assets"+first[1].GuestPath+"file.js"])
	require.Equal(t, "new", fake.objects["assets"+next[1].GuestPath+"file.js"])
	require.Equal(t, first[0].GuestPath, next[2].GuestPath)
	require.Equal(t, "index.html", next[2].IndexDocument)
	require.Equal(t, "/a", next[2].UrlPrefix)
}

func TestPushRequiresAnExactMatch(t *testing.T) {
	const dir = "/fly-statics/app/1-ABCDEFGHIJKLMNOPQRSTUVWXYZ/0/"
	const key = "assets" + dir + "file.js"
	st := &fly.Static{TigrisBucket: "assets", GuestPath: dir, UrlPrefix: "/web"}
	for _, tc := range []string{"same", "same size", "removed", "added", "missing", "type", "redirect", "read error", "listing changed", "cancel"} {
		t.Run(tc, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Mkdir("public", 0700))
			require.NoError(t, os.WriteFile("public/file.js", []byte("abc"), 0600))
			fake, client := newFakeS3(t, map[string]string{key: "abc"})
			ctx, cancel := context.WithCancel(moveContext(t))
			defer cancel()
			fake.contentTypes[key] = mime.TypeByExtension(".js")
			switch tc {
			case "same size":
				fake.objects[key] = "xyz" // Same ETag in this fake.
			case "removed":
				fake.objects["assets"+dir+"extra.txt"] = "extra"
			case "added":
				require.NoError(t, os.WriteFile("public/new.txt", []byte("new"), 0600))
			case "missing":
				delete(fake.objects, key)
			case "type":
				fake.contentTypes[key] = "application/octet-stream; changed=true"
			}
			requests := 0
			fake.beforeRead = func(w http.ResponseWriter) bool {
				requests++
				switch tc {
				case "redirect":
					w.Header().Set("X-Amz-Website-Redirect-Location", "/elsewhere")
				case "read error":
					w.WriteHeader(http.StatusForbidden)

					return true
				case "cancel":
					cancel()
				case "listing changed":
					fake.objects["assets"+dir+"later"] = "later"
				}

				return false
			}
			d := &DeployerState{
				app: &flaps.App{Name: "app"}, s3: client, bucket: "assets", releaseVersion: 2,
				appConfig: &appconfig.Config{}, originalStatics: []appconfig.Static{{GuestPath: "public", UrlPrefix: "/web"}},
			}
			err := d.Push(ctx, st)
			if tc == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
				require.Empty(t, d.appConfig.Statics)
				require.Equal(t, []string{key}, fake.keys())

				return
			}
			require.NoError(t, err)
			require.Len(t, d.appConfig.Statics, 1)
			next := d.appConfig.Statics[0]
			if tc == "same" {
				require.Equal(t, 1, requests)
				require.Equal(t, dir, next.GuestPath)
				require.Equal(t, []string{key}, fake.keys())
			} else {
				require.NotEqual(t, dir, next.GuestPath)
				require.Equal(t, "abc", fake.objects["assets"+next.GuestPath+"file.js"])
				require.NotContains(t, fake.objects, "assets"+next.GuestPath+"extra.txt")
			}
		})
	}
}

func TestPreviousPathOnlyAcceptsManagedRoutes(t *testing.T) {
	d := &DeployerState{app: &flaps.App{Name: "app"}, bucket: "assets"}
	const path = "/fly-statics/app/1-ABCDEFGHIJKLMNOPQRSTUVWXYZ/0/"
	a := &fly.Static{TigrisBucket: "assets", UrlPrefix: "/a", GuestPath: path}
	for _, st := range []*fly.Static{
		nil,
		{TigrisBucket: "elsewhere", UrlPrefix: "/a", GuestPath: path},
		{TigrisBucket: "assets", UrlPrefix: "/b", GuestPath: path},
		{TigrisBucket: "assets", UrlPrefix: "/a", GuestPath: "/fly-statics/app/1/0/"},
		{TigrisBucket: "assets", UrlPrefix: "/a", GuestPath: "/fly-statics/app2/1-ABCDEFGHIJKLMNOPQRSTUVWXYZ/0/"},
		{TigrisBucket: "assets", UrlPrefix: "/a", GuestPath: path + "../"},
	} {
		require.Empty(t, d.previousPath([]*fly.Static{st}, "/a"))
	}
	b := *a
	b.GuestPath = strings.TrimSuffix(path, "0/") + "1/"
	require.Empty(t, d.previousPath([]*fly.Static{a, &b}, "/a"))
}

func TestPushRechecksAfterFallbackUpload(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("public", 0700))
	require.NoError(t, os.WriteFile("public/data", []byte("abc"), 0600))
	const dir = "/fly-statics/app/1-ABCDEFGHIJKLMNOPQRSTUVWXYZ/"
	a, b := dir+"0/", dir+"1/"
	oldA, oldB := "assets"+a, "assets"+b
	fake, client := newFakeS3(t, map[string]string{oldA + "data": "abc", oldB + "data": "abc"})
	// Older flyctl uploads sniffed the entire zero-padded 512-byte buffer.
	for key := range fake.objects {
		fake.contentTypes[key] = "application/octet-stream"
	}
	reads, writes := 0, 0
	fake.beforeRead = func(http.ResponseWriter) bool {
		reads++
		if reads == 2 {
			// Invalidate the second directory between comparison and re-listing.
			fake.objects[oldB+"extra"] = "late"
		}

		return false
	}
	fake.beforeWrite = func() {
		writes++
		// While uploading the replacement for B, A changes as well.
		fake.objects[oldA+"extra"] = "late"
	}
	d := &DeployerState{
		app: &flaps.App{Name: "app"}, s3: client, bucket: "assets", releaseVersion: 2, appConfig: &appconfig.Config{},
		originalStatics: []appconfig.Static{{GuestPath: "public", UrlPrefix: "/a"}, {GuestPath: "public", UrlPrefix: "/b"}},
	}
	err := d.Push(moveContext(t),
		&fly.Static{TigrisBucket: "assets", UrlPrefix: "/a", GuestPath: a},
		&fly.Static{TigrisBucket: "assets", UrlPrefix: "/b", GuestPath: b},
	)
	require.NoError(t, err)
	require.Equal(t, 2, reads)
	require.NotEqual(t, a, d.appConfig.Statics[0].GuestPath)
	require.NotEqual(t, b, d.appConfig.Statics[1].GuestPath)
	require.Equal(t, 2, writes)
	require.Len(t, fake.keys(), 6)
}

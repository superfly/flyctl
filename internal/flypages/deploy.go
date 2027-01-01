package flypages

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// File is one file to deploy. It marshals to the plan's manifest entry.
type File struct {
	Path   string `json:"path"` // relative to the site root, with forward slashes
	Abs    string `json:"-"`
	Sha256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// skipDir names directories a deploy never includes.
func skipDir(name string) bool {
	switch name {
	case ".git", "node_modules", ".github", ".DS_Store":
		return true
	}

	return false
}

// WalkFiles lists and hashes the files under dir, skipping VCS and
// dependency directories.
func WalkFiles(dir string) ([]File, error) {
	var files []File
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if skipDir(info.Name()) && p != dir {
				return filepath.SkipDir
			}

			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		sum, err := sha256File(p)
		if err != nil {
			return err
		}
		files = append(files, File{Path: filepath.ToSlash(rel), Abs: p, Sha256: sum, Size: info.Size()})

		return nil
	})

	return files, err
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// UploadTarget is a presigned URL to PUT one missing blob to.
type UploadTarget struct {
	Path   string `json:"path"`
	Sha256 string `json:"sha256"`
	URL    string `json:"url"`
	// Headers the URL signs (size and checksum); sent as is so storage
	// rejects a body that doesn't match the plan.
	Headers map[string]string `json:"headers,omitempty"`
}

// DeployLimits are the per-file limits a deploy is held to.
type DeployLimits struct {
	MaxFileBytes int64 `json:"max_file_bytes"`
	// MaxMediaBytes caps audio and video on plans that limit it (0: no cap).
	MaxMediaBytes int64    `json:"max_media_bytes"`
	MediaTypes    []string `json:"media_types"`
}

// Plan says which of a deploy's blobs the API is missing.
type Plan struct {
	Created bool           `json:"created"`
	Site    Site           `json:"site"`
	Missing []string       `json:"missing"`
	Reused  int            `json:"reused"`
	Total   int            `json:"total"`
	Uploads []UploadTarget `json:"uploads"`
	Limits  DeployLimits   `json:"limits"`
	// Commit finalizes a deploy whose blobs were all uploaded directly.
	Commit string `json:"commit"`
	// Upload takes a tarball of the manifest and the blobs not uploaded directly.
	Upload string `json:"upload"`
}

// ErrPlanUnsupported means the API has no incremental deploys; deploy the
// whole site as a tarball instead.
var ErrPlanUnsupported = errors.New("the Fly Pages API doesn't support incremental deploys")

// PlanDeploy sends the manifest for the site called name (created on first
// deploy) and returns which blobs to upload.
func (c *Client) PlanDeploy(ctx context.Context, name string, spa bool, files []File) (*Plan, error) {
	q := deployQuery(name, spa)
	in := map[string]any{"files": files, "spa": spa, "upload_headers": true}
	var out Plan
	err := c.do(ctx, http.MethodPost, "/v1/deploy/plan", q, in, &out)
	var apiErr *Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound && apiErr.Code == "" && apiErr.Message == "" {
		return nil, ErrPlanUnsupported
	}
	if err != nil {
		return nil, err
	}

	return &out, nil
}

func deployQuery(name string, spa bool) url.Values {
	q := url.Values{}
	q.Set("name", name)
	if spa {
		q.Set("spa", "true")
	}

	return q
}

// DeployStarted is a deploy the API accepted and runs in the background.
type DeployStarted struct {
	Created bool `json:"created"`
	Site    Site `json:"site"`
	Deploy  struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Poll   string `json:"poll"`
	} `json:"deploy"`
	// URL is set by older APIs that deployed synchronously.
	URL string `json:"url"`
}

// Commit finalizes a deploy whose missing blobs were all uploaded directly.
func (c *Client) Commit(ctx context.Context, commitPath string, files []File) (*DeployStarted, error) {
	var out DeployStarted
	if err := c.do(ctx, http.MethodPost, commitPath, nil, map[string]any{"files": files}, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// UploadArchive posts a gzipped tarball to path: the plan's Upload path, or
// DeployPath for a whole-site deploy.
func (c *Client) UploadArchive(ctx context.Context, path string, archive []byte, progress func(n int64)) (*DeployStarted, error) {
	var body io.Reader = bytes.NewReader(archive)
	if progress != nil {
		body = &countingReader{r: body, fn: progress}
	}
	req, err := c.newRequest(ctx, http.MethodPost, c.url(path, nil), body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(archive))
	req.Header.Set("Content-Type", "application/gzip")

	var out DeployStarted
	if err := c.send(c.upload, req, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// DeployPath is the whole-site deploy endpoint for the site called name.
func DeployPath(name string, spa bool) string {
	return "/v1/deploy?" + deployQuery(name, spa).Encode()
}

// PutBlob uploads one file to its presigned URL. It never sends chunked
// encoding, which storage refuses.
func (c *Client) PutBlob(ctx context.Context, t UploadTarget, f File, progress func(n int64)) error {
	fh, err := os.Open(f.Abs)
	if err != nil {
		return err
	}
	defer fh.Close()

	var body io.Reader = fh
	if f.Size == 0 {
		// A zero-length *os.File body would be sent chunked.
		body = http.NoBody
	} else if progress != nil {
		body = &countingReader{r: fh, fn: progress}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, t.URL, body)
	if err != nil {
		return err
	}
	req.ContentLength = f.Size
	for k, v := range t.Headers {
		if !strings.EqualFold(k, "content-length") {
			req.Header.Set(k, v)
		}
	}

	resp, err := c.upload.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("uploading %s: storage returned HTTP %d: %s", f.Path, resp.StatusCode, strings.TrimSpace(string(b)))
	}

	return nil
}

// DeployStatus is a deploy job's state.
type DeployStatus struct {
	ID           string        `json:"id"`
	Status       string        `json:"status"` // queued | running | active | failed
	URL          string        `json:"url"`
	Error        string        `json:"error"`
	ErrorCode    string        `json:"error_code"`
	Warnings     []string      `json:"warnings"`
	LimitsDoc    string        `json:"limits_doc"`
	Deployment   *Deployment   `json:"deployment"`
	ConfigReport *ConfigReport `json:"config_report"`
	Rules        *struct {
		Count  int             `json:"count"`
		Errors json.RawMessage `json:"errors"`
	} `json:"rules"`
}

// GetDeployStatus fetches a deploy job's state from its poll path.
func (c *Client) GetDeployStatus(ctx context.Context, pollPath string) (*DeployStatus, error) {
	var out DeployStatus
	if err := c.do(ctx, http.MethodGet, pollPath, nil, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// WaitForDeploy polls a deploy job until it is active or failed.
func (c *Client) WaitForDeploy(ctx context.Context, pollPath string, timeout time.Duration) (*DeployStatus, error) {
	deadline := time.Now().Add(timeout)
	for {
		st, err := c.GetDeployStatus(ctx, pollPath)
		if err != nil {
			return nil, err
		}
		switch st.Status {
		case "active":
			return st, nil
		case "failed":
			return st, &Error{Code: st.ErrorCode, Message: "deploy failed: " + st.Error}
		}
		if time.Now().After(deadline) {
			return st, fmt.Errorf("timed out waiting for the deploy to finish (last status %q)", st.Status)
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return nil, err
		}
	}
}

// directThreshold: files larger than this go straight to storage; smaller
// ones are relayed, compressed, through the API, which is much faster than
// thousands of high-latency PUTs.
var directThreshold int64 = 8 << 20

// DeployEvent reports a deploy's progress.
type DeployEvent struct {
	// Phase is "plan", "upload", "archive" or "process".
	Phase string
	// Reused, Direct and Relayed count files, once the plan is in.
	Reused, Total, Direct, Relayed int
	// Bytes and TotalBytes count the upload.
	Bytes, TotalBytes int64
}

// DeployOptions configure Deploy.
type DeployOptions struct {
	Name string
	SPA  bool
	// Progress, if set, is called as the deploy proceeds, possibly from
	// several goroutines at once.
	Progress func(DeployEvent)
	// Timeout bounds the wait for the API to process the deploy.
	Timeout time.Duration
}

// DeployResult is a finished deploy.
type DeployResult struct {
	URL       string        `json:"url"`
	SiteID    string        `json:"site_id,omitempty"`
	DeployID  string        `json:"deploy_id,omitempty"`
	Created   bool          `json:"created"`
	Anonymous bool          `json:"anonymous"`
	Status    string        `json:"status"`
	Warnings  []string      `json:"warnings,omitempty"`
	Config    *ConfigReport `json:"config_report,omitempty"`
	// Not in the JSON result.
	RulesCount int    `json:"-"`
	LimitsDoc  string `json:"-"`
}

// Deploy publishes files as the site opts.Name: it plans the deploy, uploads
// only the blobs the API is missing (large ones straight to storage, the rest
// in one compressed archive), commits, and waits for the deploy to go live.
// An API without incremental deploys gets the whole site as a tarball.
func (c *Client) Deploy(ctx context.Context, dir string, files []File, opts DeployOptions) (*DeployResult, error) {
	progress := opts.Progress
	if progress == nil {
		progress = func(DeployEvent) {}
	}
	if opts.Timeout == 0 {
		opts.Timeout = 20 * time.Minute
	}

	progress(DeployEvent{Phase: "plan", Total: len(files)})
	plan, err := c.PlanDeploy(ctx, opts.Name, opts.SPA, files)
	var started *DeployStarted
	switch {
	case errors.Is(err, ErrPlanUnsupported):
		archive, err := TarGz(dir)
		if err != nil {
			return nil, fmt.Errorf("building archive: %w", err)
		}
		size := int64(len(archive))
		var sent atomic.Int64
		progress(DeployEvent{Phase: "archive", Total: len(files), TotalBytes: size})
		started, err = c.UploadArchive(ctx, DeployPath(opts.Name, opts.SPA), archive, func(n int64) {
			progress(DeployEvent{Phase: "archive", Total: len(files), Bytes: sent.Add(n), TotalBytes: size})
		})
		if err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if err := CheckFileLimits(files, plan.Limits); err != nil {
			return nil, err
		}
		if started, err = c.uploadPlanned(ctx, plan, files, progress); err != nil {
			return nil, err
		}
	}

	res := &DeployResult{
		SiteID:   started.Site.ID,
		DeployID: started.Deploy.ID,
		Created:  started.Created,
		Status:   "active",
	}
	if plan != nil && plan.Created {
		res.Created = true
	}
	if res.SiteID == "" && plan != nil {
		res.SiteID = plan.Site.ID
	}
	if started.Deploy.Poll == "" {
		// An older API that deployed synchronously.
		res.URL = started.URL
		return res, nil
	}

	progress(DeployEvent{Phase: "process"})
	st, err := c.WaitForDeploy(ctx, started.Deploy.Poll, opts.Timeout)
	if err != nil {
		return nil, err
	}
	res.URL = st.URL
	res.Warnings = st.Warnings
	res.LimitsDoc = st.LimitsDoc
	res.Config = st.ConfigReport
	if st.Rules != nil {
		res.RulesCount = st.Rules.Count
	}

	return res, nil
}

// uploadPlanned uploads what the plan says is missing and starts the deploy.
func (c *Client) uploadPlanned(ctx context.Context, plan *Plan, files []File, progress func(DeployEvent)) (*DeployStarted, error) {
	byPath := make(map[string]File, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}
	targets := make(map[string]UploadTarget, len(plan.Uploads))
	for _, u := range plan.Uploads {
		targets[u.Path] = u
	}

	// Large files go straight to storage when the plan offers a URL. The rest
	// are relayed, compressed, through the API.
	var direct []UploadTarget
	relay := map[string]bool{}
	var directBytes int64
	for _, p := range plan.Missing {
		f, ok := byPath[p]
		if !ok {
			return nil, fmt.Errorf("the deploy plan names %q, which isn't in the manifest", p)
		}
		if t, ok := targets[p]; ok && f.Size > directThreshold {
			direct = append(direct, t)
			directBytes += f.Size
		} else {
			relay[p] = true
		}
	}

	ev := DeployEvent{Phase: "upload", Reused: plan.Reused, Total: plan.Total, Direct: len(direct), Relayed: len(relay), TotalBytes: directBytes}
	progress(ev)

	if len(direct) > 0 {
		var sent atomic.Int64
		err := parallel(ctx, direct, 16, func(ctx context.Context, t UploadTarget) error {
			return c.PutBlob(ctx, t, byPath[t.Path], func(n int64) {
				e := ev
				e.Bytes = sent.Add(n)
				progress(e)
			})
		})
		if err != nil {
			return nil, err
		}
	}

	// Nothing left to relay: commit the manifest.
	if len(relay) == 0 && plan.Commit != "" {
		return c.Commit(ctx, plan.Commit, files)
	}

	archive, err := TarGzIncremental(files, relay)
	if err != nil {
		return nil, fmt.Errorf("building archive: %w", err)
	}
	size := int64(len(archive))
	var sent atomic.Int64
	ae := DeployEvent{Phase: "archive", Reused: plan.Reused, Total: plan.Total, Direct: len(direct), Relayed: len(relay), TotalBytes: size}
	progress(ae)

	return c.UploadArchive(ctx, plan.Upload, archive, func(n int64) {
		e := ae
		e.Bytes = sent.Add(n)
		progress(e)
	})
}

// parallel runs fn on each item with at most n at once, returning the first error.
func parallel[T any](ctx context.Context, items []T, n int, fn func(context.Context, T) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for _, it := range items {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(it T) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(ctx, it); err != nil {
				once.Do(func() { first = err; cancel() })
			}
		}(it)
	}
	wg.Wait()
	if first == nil && ctx.Err() != nil {
		return ctx.Err()
	}

	return first
}

type countingReader struct {
	r  io.Reader
	fn func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.fn(int64(n))
	}

	return n, err
}

// TarGz builds a gzipped tarball of dir, skipping what WalkFiles skips.
func TarGz(dir string) ([]byte, error) {
	files, err := WalkFiles(dir)
	if err != nil {
		return nil, err
	}

	return writeTarGz(nil, files, nil)
}

// TarGzIncremental builds a gzipped tarball of the full manifest
// (.fpmanifest.json) and only the files in include.
func TarGzIncremental(files []File, include map[string]bool) ([]byte, error) {
	man, err := json.Marshal(files)
	if err != nil {
		return nil, err
	}

	return writeTarGz(man, files, include)
}

func writeTarGz(manifest []byte, files []File, include map[string]bool) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	if manifest != nil {
		if err := tw.WriteHeader(&tar.Header{Name: ".fpmanifest.json", Mode: 0o644, Size: int64(len(manifest))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(manifest); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		if include != nil && !include[f.Path] {
			continue
		}
		if err := addFile(tw, f); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func addFile(tw *tar.Writer, f File) error {
	fh, err := os.Open(f.Abs)
	if err != nil {
		return err
	}
	defer fh.Close()
	if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: 0o644, Size: f.Size}); err != nil {
		return err
	}
	_, err = io.CopyN(tw, fh, f.Size)

	return err
}

// ObjectStorageHint suggests where large media belongs.
const ObjectStorageHint = "Put large media in object storage (e.g. a Tigris bucket: fly storage create)\nand link to it from your site."

// CheckFileLimits fails before any upload when a file is over a limit the
// plan reported: the per-file cap, or the media cap.
func CheckFileLimits(files []File, l DeployLimits) error {
	var lines []string
	for _, f := range files {
		switch {
		case l.MaxFileBytes > 0 && f.Size > l.MaxFileBytes:
			lines = append(lines, fmt.Sprintf("  %s  %s (limit %s)", f.Path, HumanBytes(f.Size), HumanBytes(l.MaxFileBytes)))
		case l.MaxMediaBytes > 0 && f.Size > l.MaxMediaBytes:
			if t := mediaType(f, l.MediaTypes); t != "" {
				lines = append(lines, fmt.Sprintf("  %s  %s, %s (media limit %s)", f.Path, t, HumanBytes(f.Size), HumanBytes(l.MaxMediaBytes)))
			}
		}
	}
	if len(lines) == 0 {
		return nil
	}
	sort.Strings(lines)

	return fmt.Errorf("%d file(s) are over a limit:\n%s\n%s", len(lines), strings.Join(lines, "\n"), ObjectStorageHint)
}

// mediaType returns f's type when it starts with one of prefixes (e.g.
// "video/"), by extension or else by its first bytes.
func mediaType(f File, prefixes []string) string {
	if len(prefixes) == 0 {
		prefixes = []string{"video/", "audio/"}
	}
	match := func(t string) bool {
		for _, p := range prefixes {
			if strings.HasPrefix(t, p) {
				return true
			}
		}

		return false
	}
	if t, _, _ := strings.Cut(mime.TypeByExtension(strings.ToLower(filepath.Ext(f.Path))), ";"); match(t) {
		return t
	}
	if f.Abs == "" {
		return ""
	}
	fh, err := os.Open(f.Abs)
	if err != nil {
		return ""
	}
	defer fh.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(fh, head)
	if t, _, _ := strings.Cut(http.DetectContentType(head[:n]), ";"); match(t) {
		return t
	}

	return ""
}

// HumanBytes formats n in binary units.
func HumanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

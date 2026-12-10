package root

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const releaseSHA = "${{ inputs.release_sha }}"

type workflowTrigger struct {
	Inputs map[string]workflowInput `yaml:"inputs"`
}

type workflowInput struct {
	Required bool   `yaml:"required"`
	Type     string `yaml:"type"`
}

type releaseWorkflow struct {
	On          map[string]workflowTrigger    `yaml:"on"`
	Permissions map[string]string             `yaml:"permissions"`
	Concurrency releaseWorkflowConcurrency    `yaml:"concurrency"`
	Jobs        map[string]releaseWorkflowJob `yaml:"jobs"`
}

type releaseWorkflowConcurrency struct {
	Group            string `yaml:"group"`
	CancelInProgress bool   `yaml:"cancel-in-progress"`
}

type automaticReleaseWorkflow struct {
	Permissions map[string]string             `yaml:"permissions"`
	Jobs        map[string]releaseWorkflowJob `yaml:"jobs"`
}

type releaseWorkflowJob struct {
	If          string                `yaml:"if"`
	Needs       yaml.Node             `yaml:"needs"`
	Permissions map[string]string     `yaml:"permissions"`
	Steps       []releaseWorkflowStep `yaml:"steps"`
}

type releaseWorkflowStep struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
	With map[string]string `yaml:"with"`
}

func TestReleaseWorkflowUsesExactTrustedTagAndCommit(t *testing.T) {
	workflow := readWorkflow(t, "publish-release.yml")
	_, err := os.Stat("../../../.github/workflows/release.yml")
	require.ErrorIs(t, err, os.ErrNotExist, "the legacy tag-triggered workflow identity must stay retired")

	require.Equal(t, map[string]workflowTrigger{
		"workflow_dispatch": {Inputs: map[string]workflowInput{
			"release_tag": {Required: true, Type: "string"},
			"release_sha": {Required: true, Type: "string"},
		}},
	}, workflow.On)
	require.Equal(t, map[string]string{"contents": "read"}, workflow.Permissions)
	require.Equal(t, "publish-release-${{ inputs.release_tag }}", workflow.Concurrency.Group)
	require.False(t, workflow.Concurrency.CancelInProgress)

	meta := workflow.Jobs["meta"]
	require.Equal(t, "github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/master'", meta.If)
	require.Equal(t, map[string]string{"contents": "read"}, meta.Permissions)
	requireCheckoutRef(t, "meta", meta, releaseSHA)
	verifyIndex := requireRun(t, "meta", meta, `git merge-base --is-ancestor "$RELEASE_SHA" refs/remotes/origin/master`)
	tagCheckIndex := requireRun(t, "meta", meta, `test "$(git rev-list -n 1 "$RELEASE_TAG")" = "$RELEASE_SHA"`)
	setupIndex := requireAction(t, "meta", meta, "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5")
	require.Less(t, verifyIndex, setupIndex, "commit trust must be verified before repository code runs")
	require.Less(t, tagCheckIndex, setupIndex, "tag identity must be verified before repository code runs")
	requireRun(t, "meta", meta, `git tag "$RELEASE_TAG" "$RELEASE_SHA"`)
	require.Equal(t, "refs/tags/${{ inputs.release_tag }}", stepNamed(t, meta, "Generate release meta").Env["FLYCTL_RELEASE_REF"])
	require.Empty(t, stepNamed(t, meta, "Generate release meta").Env["GITHUB_REF"])
	require.NotContains(t, strings.Join(stepScripts(meta), "\n"), "git push", "meta must not publish a tag before builds pass")

	for _, name := range []string{"build", "release"} {
		job := workflow.Jobs[name]
		requireJobNeeds(t, name, job, "meta")
		requireCheckoutRef(t, name, job, releaseSHA)
	}

	require.Equal(t, map[string]string{"contents": "read"}, workflow.Jobs["build"].Permissions)
	require.Equal(t, map[string]string{"contents": "write", "packages": "write"}, workflow.Jobs["release"].Permissions)
	require.False(t, hasActionPrefix(workflow.Jobs["build"], "docker/login-action@"))
	requireActionPrefix(t, "release", workflow.Jobs["release"], "docker/login-action@")
	requireGoReleaserTag(t, workflow.Jobs["build"])
	requireGoReleaserTag(t, workflow.Jobs["release"])
	requireRun(t, "build", workflow.Jobs["build"], `git tag "$RELEASE_TAG" "$RELEASE_SHA"`)
	publishIndex := requireRun(t, "release", workflow.Jobs["release"], `git push origin "refs/tags/$RELEASE_TAG"`)
	requireRun(t, "release", workflow.Jobs["release"], `git ls-remote origin "refs/tags/$RELEASE_TAG^{}"`)
	require.Less(t, requireUploadIndex(t, workflow.Jobs["release"], "build-artifacts", ""), publishIndex,
		"a failed artifact assembly must not strand a release tag")
	preserveIndex := requireRun(t, "build", workflow.Jobs["build"], `tar -C dist -czf "dist-$GOOS.tar.gz" "$GOOS"`)
	require.Less(t, preserveIndex, requireUploadIndex(t, workflow.Jobs["build"], "dist-${{ matrix.GOOS }}", "dist-${{ matrix.GOOS }}.tar.gz"))
	requireDownload(t, workflow.Jobs["release"], "dist-linux", ".release-parts/linux")
	requireDownload(t, workflow.Jobs["release"], "dist-darwin", ".release-parts/darwin")
	requireDownload(t, workflow.Jobs["release"], "dist-windows", ".release-parts/windows")
	requireRun(t, "release", workflow.Jobs["release"], `tar -xzf "$archive" -C dist`)
}

func TestAutomaticReleaseDispatchesExactTagAndCommit(t *testing.T) {
	workflow := readAutomaticWorkflow(t)
	require.Equal(t, "write", workflow.Permissions["actions"])
	require.Equal(t, "read", workflow.Permissions["contents"])

	job := workflow.Jobs["release"]
	bumpIndex := requireAction(t, "release", job, "superfly/github-tag-action@8bc39420fb4de4bbf8b749279629e8f1fb380a86")
	require.Equal(t, "true", job.Steps[bumpIndex].Env["DRY_RUN"])
	dispatchIndex := requireRun(t, "release", job, `-f "release_tag=$RELEASE_TAG"`)
	require.Contains(t, job.Steps[dispatchIndex].Run, "gh workflow run publish-release.yml --ref master")
	require.Contains(t, job.Steps[dispatchIndex].Run, `-f "release_sha=$GITHUB_SHA"`)
}

func TestManualReleaseScriptsDispatchExactTagAndCommit(t *testing.T) {
	for _, name := range []string{"bump_version.sh", "force_bump_version.sh"} {
		data, err := os.ReadFile("../../../scripts/" + name)
		require.NoError(t, err)
		script := string(data)
		require.Contains(t, script, `if [[ "$BRANCH" != "master" ]]`)
		require.Contains(t, script, "gh workflow run publish-release.yml --ref master")
		require.Contains(t, script, `-f "release_tag=${new_version}"`)
		require.Contains(t, script, `-f "release_sha=${release_sha}"`)
		require.NotContains(t, script, "git push", "%s must not publish tags outside the trusted workflow", name)
	}

	dev, err := os.ReadFile("../../../scripts/dev_release.sh")
	require.NoError(t, err)
	require.Contains(t, string(dev), "no longer supported")
	require.NotContains(t, string(dev), "git push")
}

func TestReleaseConfigMarksPrereleases(t *testing.T) {
	data, err := os.ReadFile("../../../.goreleaser.2.yml")
	require.NoError(t, err)
	require.Contains(t, string(data), "prerelease: auto")
	require.Contains(t, string(data), `make_latest: "{{ if .Prerelease }}false{{ else }}true{{ end }}"`)
	require.Contains(t, string(data), "dockers_v2:")
	require.NotContains(t, string(data), "\ndockers:\n")
	require.Contains(t, string(data), `"{{ if not .Prerelease }}latest{{ end }}"`)
	require.Contains(t, string(data), "dockerfile: Dockerfile.goreleaser-v2")
	require.Contains(t, string(data), "dockerfile: Dockerfile.mcp.goreleaser-v2")

	legacy, err := os.ReadFile("../../../.goreleaser.yml")
	require.NoError(t, err)
	require.Contains(t, string(legacy), "dockers:")
	require.Contains(t, mustReadFile(t, "../../../Dockerfile"), "COPY flyctl /")
	require.Contains(t, mustReadFile(t, "../../../Dockerfile.mcp"), "COPY flyctl /usr/bin")
	require.Contains(t, mustReadFile(t, "../../../Dockerfile.goreleaser-v2"), "COPY linux/amd64/flyctl /")
	require.Contains(t, mustReadFile(t, "../../../Dockerfile.mcp.goreleaser-v2"), "COPY linux/amd64/flyctl /usr/bin")
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func readWorkflow(t *testing.T, name string) releaseWorkflow {
	t.Helper()
	data, err := os.ReadFile("../../../.github/workflows/" + name)
	require.NoError(t, err)
	var workflow releaseWorkflow
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	return workflow
}

func readAutomaticWorkflow(t *testing.T) automaticReleaseWorkflow {
	t.Helper()
	data, err := os.ReadFile("../../../.github/workflows/auto-release.yml")
	require.NoError(t, err)
	var workflow automaticReleaseWorkflow
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	return workflow
}

func requireCheckoutRef(t *testing.T, jobName string, job releaseWorkflowJob, want string) {
	t.Helper()
	var checkouts int
	for _, step := range job.Steps {
		if step.Uses != "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1" {
			continue
		}
		checkouts++
		require.Equal(t, want, step.With["ref"], "%s job checks out another revision", jobName)
	}
	require.Equal(t, 1, checkouts, "%s job must have exactly one pinned checkout", jobName)
}

func requireJobNeeds(t *testing.T, jobName string, job releaseWorkflowJob, want string) {
	t.Helper()
	switch job.Needs.Kind {
	case yaml.ScalarNode:
		require.Equal(t, want, job.Needs.Value, "%s job bypasses trust verification", jobName)
	case yaml.SequenceNode:
		var needs []string
		require.NoError(t, job.Needs.Decode(&needs))
		require.Contains(t, needs, want, "%s job bypasses trust verification", jobName)
	default:
		t.Fatalf("%s job has no needs dependency", jobName)
	}
}

func requireAction(t *testing.T, jobName string, job releaseWorkflowJob, want string) int {
	t.Helper()
	for i, step := range job.Steps {
		if step.Uses == want {
			return i
		}
	}
	t.Fatalf("%s job does not use %s", jobName, want)
	return -1
}

func requireActionPrefix(t *testing.T, jobName string, job releaseWorkflowJob, prefix string) int {
	t.Helper()
	for i, step := range job.Steps {
		if strings.HasPrefix(step.Uses, prefix) {
			return i
		}
	}
	t.Fatalf("%s job does not use an action with prefix %s", jobName, prefix)
	return -1
}

func hasActionPrefix(job releaseWorkflowJob, prefix string) bool {
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, prefix) {
			return true
		}
	}
	return false
}

func stepNamed(t *testing.T, job releaseWorkflowJob, name string) releaseWorkflowStep {
	t.Helper()
	for _, step := range job.Steps {
		if step.Name == name {
			return step
		}
	}
	t.Fatalf("job has no step named %s", name)
	return releaseWorkflowStep{}
}

func requireRun(t *testing.T, jobName string, job releaseWorkflowJob, want string) int {
	t.Helper()
	for i, step := range job.Steps {
		if strings.Contains(step.Run, want) {
			return i
		}
	}
	t.Fatalf("%s job does not run %s", jobName, want)
	return -1
}

func requireGoReleaserTag(t *testing.T, job releaseWorkflowJob) {
	t.Helper()
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "goreleaser/goreleaser-action@") {
			require.Equal(t, "${{ inputs.release_tag }}", step.Env["GORELEASER_CURRENT_TAG"])
			return
		}
	}
	t.Fatal("job has no GoReleaser step")
}

func requireUpload(t *testing.T, job releaseWorkflowJob, name, path string) {
	t.Helper()
	requireUploadIndex(t, job, name, path)
}

func requireUploadIndex(t *testing.T, job releaseWorkflowJob, name, path string) int {
	t.Helper()
	for _, step := range job.Steps {
		if step.Uses == "actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9" && step.With["name"] == name {
			require.Equal(t, "true", step.With["overwrite"], "%s must support same-run retries", name)
			if path != "" {
				require.Equal(t, path, step.With["path"])
			}
			for i, candidate := range job.Steps {
				if candidate.Name == step.Name && candidate.Uses == step.Uses {
					return i
				}
			}
		}
	}
	t.Fatalf("build job does not upload %s from %s", name, path)
	return -1
}

func requireDownload(t *testing.T, job releaseWorkflowJob, name, path string) {
	t.Helper()
	for _, step := range job.Steps {
		if step.Uses == "actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333" && step.With["name"] == name {
			require.Equal(t, path, step.With["path"])
			return
		}
	}
	t.Fatalf("release job does not download %s to %s", name, path)
}

func stepScripts(job releaseWorkflowJob) []string {
	scripts := make([]string, 0, len(job.Steps))
	for _, step := range job.Steps {
		scripts = append(scripts, step.Run)
	}
	return scripts
}

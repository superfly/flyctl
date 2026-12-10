package root

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const releaseSHA = "${{ inputs.release_sha || github.event.workflow_run.head_sha }}"

type workflowTrigger struct {
	Workflows []string                 `yaml:"workflows"`
	Types     []string                 `yaml:"types"`
	Inputs    map[string]workflowInput `yaml:"inputs"`
}

type workflowInput struct {
	Required bool   `yaml:"required"`
	Type     string `yaml:"type"`
}

type releaseWorkflow struct {
	On          map[string]workflowTrigger    `yaml:"on"`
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
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
}

func TestReleaseWorkflowOnlyExecutesTrustedCommits(t *testing.T) {
	workflow := readReleaseWorkflow(t)

	require.Equal(t, []string{"Automatically release a new version of flyctl"}, workflow.On["workflow_run"].Workflows)
	require.Equal(t, []string{"completed"}, workflow.On["workflow_run"].Types)
	require.Equal(t, workflowInput{Required: true, Type: "string"}, workflow.On["workflow_dispatch"].Inputs["release_sha"])
	require.Len(t, workflow.On, 2)
	require.Equal(t, map[string]string{"contents": "read"}, workflow.Permissions)

	meta := workflow.Jobs["meta"]
	require.Equal(t, `(github.event_name == 'workflow_run' && github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.head_repository.full_name == github.repository && github.event.workflow_run.head_branch == 'master') || (github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/master')`, strings.Join(strings.Fields(meta.If), " "))
	requireCheckoutRef(t, "meta", meta, releaseSHA)
	verifyIndex := requireRun(t, "meta", meta, "git merge-base --is-ancestor \"$RELEASE_SHA\" refs/remotes/origin/master")
	setupIndex := requireAction(t, "meta", meta, "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5")
	require.Less(t, verifyIndex, setupIndex, "release commit must be verified before repository code can run")

	for _, name := range []string{"build", "release"} {
		job := workflow.Jobs[name]
		requireJobNeeds(t, name, job, "meta")
		requireCheckoutRef(t, name, job, releaseSHA)
	}

	require.Equal(t, map[string]string{"contents": "read", "packages": "write"}, workflow.Jobs["build"].Permissions)
	require.Equal(t, map[string]string{"contents": "write"}, workflow.Jobs["release"].Permissions)
	requireUpload(t, workflow.Jobs["build"], "dist-${{ matrix.GOOS }}", "dist/${{ matrix.GOOS }}")
	requireDownload(t, workflow.Jobs["release"], "dist-linux", "dist/linux")
	requireDownload(t, workflow.Jobs["release"], "dist-darwin", "dist/darwin")
	requireDownload(t, workflow.Jobs["release"], "dist-windows", "dist/windows")
}

func TestManualReleaseDispatchesTrustedWorkflow(t *testing.T) {
	data, err := os.ReadFile("../../../scripts/bump_version.sh")
	require.NoError(t, err)

	script := string(data)
	require.Contains(t, script, "release_sha=$(git rev-parse HEAD)")
	branchGuard := strings.Index(script, `if [[ "$BRANCH" != "master" ]]`)
	preflight := strings.Index(script, "gh auth status --active --hostname github.com")
	push := strings.Index(script, `git push "${ORIGIN}" tag "$new_version"`)
	dispatch := strings.Index(script, `gh workflow run release.yml --ref master -f "release_sha=${release_sha}"`)
	require.NotEqual(t, -1, branchGuard)
	require.NotEqual(t, -1, preflight)
	require.NotEqual(t, -1, push)
	require.NotEqual(t, -1, dispatch)
	require.Less(t, branchGuard, push, "non-master releases must be rejected before the tag is pushed")
	require.Less(t, preflight, push, "GitHub authentication must be checked before the tag is pushed")
	require.Less(t, push, dispatch, "the release tag must exist before the workflow is dispatched")
}

func readReleaseWorkflow(t *testing.T) releaseWorkflow {
	t.Helper()

	data, err := os.ReadFile("../../../.github/workflows/release.yml")
	require.NoError(t, err)

	var workflow releaseWorkflow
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
		require.Equal(t, want, step.With["ref"], "%s job checks out an untrusted revision", jobName)
	}
	require.Equal(t, 1, checkouts, "%s job must have exactly one pinned checkout", jobName)
}

func requireJobNeeds(t *testing.T, jobName string, job releaseWorkflowJob, want string) {
	t.Helper()

	switch job.Needs.Kind {
	case yaml.ScalarNode:
		require.Equal(t, want, job.Needs.Value, "%s job can run without trust verification", jobName)
	case yaml.SequenceNode:
		var needs []string
		require.NoError(t, job.Needs.Decode(&needs))
		require.Contains(t, needs, want, "%s job can run without trust verification", jobName)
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

func requireUpload(t *testing.T, job releaseWorkflowJob, name, path string) {
	t.Helper()

	for _, step := range job.Steps {
		if step.Uses == "actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9" && step.With["name"] == name {
			require.Equal(t, path, step.With["path"])

			return
		}
	}

	t.Fatalf("build job does not upload %s from %s", name, path)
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

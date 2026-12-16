package root

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestReleaseWorkflowOnlyRunsAfterTrustedRelease(t *testing.T) {
	_, err := os.Stat("../../../.github/workflows/release.yml")
	require.ErrorIs(t, err, os.ErrNotExist)

	data, err := os.ReadFile("../../../.github/workflows/publish-release.yml")
	require.NoError(t, err)

	var workflow struct {
		On map[string]struct {
			Workflows []string `yaml:"workflows"`
			Branches  []string `yaml:"branches"`
			Types     []string `yaml:"types"`
		} `yaml:"on"`
		Jobs map[string]struct {
			If    string   `yaml:"if"`
			Needs []string `yaml:"needs"`
			Steps []struct {
				Name string            `yaml:"name"`
				Run  string            `yaml:"run"`
				Env  map[string]string `yaml:"env"`
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	require.Equal(t, []string{"Automatically release a new version of flyctl"}, workflow.On["workflow_run"].Workflows)
	require.Equal(t, []string{"master"}, workflow.On["workflow_run"].Branches)
	require.Equal(t, []string{"completed"}, workflow.On["workflow_run"].Types)
	require.Len(t, workflow.On, 1)
	require.Equal(t,
		"github.event.workflow_run.conclusion == 'success' && "+
			"github.event.workflow_run.head_repository.full_name == github.repository && "+
			"github.event.workflow_run.head_branch == 'master' && "+
			"(github.event.workflow_run.event == 'schedule' || "+
			"github.event.workflow_run.event == 'workflow_dispatch')",
		workflow.Jobs["meta"].If,
	)
	require.Equal(t, []string{"meta"}, workflow.Jobs["build"].Needs)
	require.ElementsMatch(t, []string{"meta", "build"}, workflow.Jobs["release"].Needs)

	verifyIndex := -1
	firstRepositoryCodeIndex := -1
	for i, step := range workflow.Jobs["meta"].Steps {
		if step.Name == "Verify release commit is on master" {
			verifyIndex = i
			require.Equal(t, "${{ github.event.workflow_run.head_sha }}", step.Env["RELEASE_SHA"])
			require.Contains(t, step.Run, `test "$(git rev-parse HEAD)" = "$RELEASE_SHA"`)
			require.Contains(t, step.Run, `git merge-base --is-ancestor "$RELEASE_SHA" refs/remotes/origin/master`)
			require.NotContains(t, step.Run, "|| true")
		}
		if strings.Contains(step.Run, "go run") && firstRepositoryCodeIndex == -1 {
			firstRepositoryCodeIndex = i
		}
	}
	require.NotEqual(t, -1, verifyIndex)
	require.NotEqual(t, -1, firstRepositoryCodeIndex)
	require.Less(t, verifyIndex, firstRepositoryCodeIndex)

	for _, jobName := range []string{"meta", "build", "release"} {
		var checkouts int
		for _, step := range workflow.Jobs[jobName].Steps {
			if len(step.Uses) >= len("actions/checkout@") && step.Uses[:len("actions/checkout@")] == "actions/checkout@" {
				checkouts++
				require.Equal(t, "${{ github.event.workflow_run.head_sha }}", step.With["ref"])
			}
		}
		require.Equal(t, 1, checkouts, "%s must check out the exact trusted producer commit", jobName)
	}
}

func TestReleaseWorkflowAttestsPublishedArchives(t *testing.T) {
	data, err := os.ReadFile("../../../.github/workflows/publish-release.yml")
	require.NoError(t, err)

	var workflow struct {
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				ID              string            `yaml:"id"`
				If              string            `yaml:"if"`
				Uses            string            `yaml:"uses"`
				With            map[string]string `yaml:"with"`
				ContinueOnError bool              `yaml:"continue-on-error"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	for _, permission := range []string{"id-token", "attestations"} {
		require.NotContains(t, workflow.Permissions, permission)
		for name, job := range workflow.Jobs {
			if name != "release" {
				require.NotContains(t, job.Permissions, permission)
			}
		}
	}
	release := workflow.Jobs["release"]
	require.Equal(t, map[string]string{
		"contents": "write", "packages": "write", "id-token": "write", "attestations": "write",
	}, release.Permissions)

	published := false
	attestations := 0
	for _, step := range release.Steps {
		if step.ID == "publish" {
			require.Equal(t, "continue --merge", step.With["args"])
			published = true
		}
		if strings.HasPrefix(step.Uses, "actions/attest@") {
			attestations++
			require.True(t, published)
			require.Equal(t, "steps.publish.outcome == 'success'", step.If)
			require.False(t, step.ContinueOnError)
			require.Equal(t, "dist/flyctl_${{ needs.meta.outputs.version }}_checksums.txt", step.With["subject-checksums"])
		}
	}
	require.Equal(t, 1, attestations)
}

func TestManualReleaseScriptsUseTrustedWorkflow(t *testing.T) {
	autoReleaseData, err := os.ReadFile("../../../.github/workflows/auto-release.yml")
	require.NoError(t, err)
	var autoRelease struct {
		On map[string]yaml.Node `yaml:"on"`
	}
	require.NoError(t, yaml.Unmarshal(autoReleaseData, &autoRelease))
	require.Contains(t, autoRelease.On, "schedule")
	require.Contains(t, autoRelease.On, "workflow_dispatch")

	bumpData, err := os.ReadFile("../../../scripts/bump_version.sh")
	require.NoError(t, err)
	require.Contains(t, string(bumpData), "gh workflow run auto-release.yml --repo superfly/flyctl --ref master")
	require.NotContains(t, string(bumpData), "git push")

	forceData, err := os.ReadFile("../../../scripts/force_bump_version.sh")
	require.NoError(t, err)
	require.Contains(t, string(forceData), "Forced releases are not supported")
	require.NotContains(t, string(forceData), "gh workflow run")
	require.NotContains(t, string(forceData), "git push")
}

func TestManualReleaseScriptDispatchesOnlyTrustedPatchReleases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("release script requires bash")
	}

	binDir := t.TempDir()
	ghPath := filepath.Join(binDir, "gh")
	require.NoError(t, os.WriteFile(ghPath, []byte("#!/usr/bin/env bash\nprintf '%s\\n' \"$*\"\n"), 0o700))
	path := binDir + string(os.PathListSeparator) + os.Getenv("PATH")

	for _, tc := range []struct {
		name       string
		args       []string
		input      string
		wantExit   int
		wantOutput string
	}{
		{name: "default", input: "y", wantOutput: "workflow run auto-release.yml --repo superfly/flyctl --ref master"},
		{name: "explicit patch", args: []string{"patch"}, input: "y", wantOutput: "workflow run auto-release.yml --repo superfly/flyctl --ref master"},
		{name: "cancelled", input: "n"},
		{name: "prerelease shorthand", args: []string{"prerel"}, input: "y", wantExit: 1},
		{name: "prerelease argument", args: []string{"patch", "prerel"}, input: "y", wantExit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("../../../scripts/bump_version.sh", tc.args...)
			cmd.Env = append(os.Environ(), "PATH="+path)
			cmd.Stdin = strings.NewReader(tc.input)
			output, err := cmd.CombinedOutput()
			if tc.wantExit == 0 {
				require.NoError(t, err)
			} else {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, tc.wantExit, exitErr.ExitCode())
			}
			require.Contains(t, string(output), tc.wantOutput)
			if tc.wantOutput == "" {
				require.NotContains(t, string(output), "workflow run")
			}
		})
	}

	cmd := exec.Command("../../../scripts/force_bump_version.sh")
	cmd.Env = append(os.Environ(), "PATH="+path)
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 1, exitErr.ExitCode())
	require.NotContains(t, string(output), "workflow run")
}

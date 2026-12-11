package root

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestReleaseWorkflowOnlyRunsAfterTrustedRelease(t *testing.T) {
	data, err := os.ReadFile("../../../.github/workflows/release.yml")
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

	var verifiedReleaseCommit bool
	for _, step := range workflow.Jobs["meta"].Steps {
		if step.Name == "Verify release commit is on master" {
			verifiedReleaseCommit = true
			require.Equal(t, "${{ github.event.workflow_run.head_sha }}", step.Env["RELEASE_SHA"])
			require.Contains(t, step.Run, `test "$(git rev-parse HEAD)" = "$RELEASE_SHA"`)
			require.Contains(t, step.Run, `git merge-base --is-ancestor "$RELEASE_SHA" refs/remotes/origin/master`)
		}
	}
	require.True(t, verifiedReleaseCommit)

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

func TestManualReleaseScriptsUseTrustedWorkflow(t *testing.T) {
	autoReleaseData, err := os.ReadFile("../../../.github/workflows/auto-release.yml")
	require.NoError(t, err)
	var autoRelease struct {
		On map[string]yaml.Node `yaml:"on"`
	}
	require.NoError(t, yaml.Unmarshal(autoReleaseData, &autoRelease))
	require.Contains(t, autoRelease.On, "schedule")
	require.Contains(t, autoRelease.On, "workflow_dispatch")

	for _, name := range []string{"bump_version.sh", "force_bump_version.sh"} {
		data, err := os.ReadFile("../../../scripts/" + name)
		require.NoError(t, err)
		require.Contains(t, string(data), "gh workflow run auto-release.yml --repo superfly/flyctl --ref master")
		require.NotContains(t, string(data), "git push")
	}
}

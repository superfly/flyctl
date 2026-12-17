package root

import (
	"encoding/json"
	"fmt"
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
		Permissions map[string]string
		Jobs        map[string]struct {
			Permissions map[string]string
			Needs       []string
			If          string
			Outputs     map[string]string
			Steps       []struct {
				ID, If, Run, Uses string
				Env, With         map[string]string
				ContinueOnError   bool `yaml:"continue-on-error"`
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	for _, permission := range []string{"id-token", "attestations"} {
		require.NotContains(t, workflow.Permissions, permission)
		for name, job := range workflow.Jobs {
			if name != "attest" {
				require.NotContains(t, job.Permissions, permission)
			}
		}
	}
	release := workflow.Jobs["release"]
	require.Equal(t, "${{ steps.publish.outcome }}", release.Outputs["published"])
	require.Equal(t, "${{ steps.manifest.outputs.checksums }}", release.Outputs["checksums"])
	var capture string
	published := false
	for _, step := range release.Steps {
		switch step.ID {
		case "publish":
			require.Equal(t, "continue --merge", step.With["args"])
			published = true
		case "manifest":
			require.True(t, published)
			require.Equal(t, "steps.publish.outcome == 'success'", step.If)
			capture = step.Run
		}
	}
	require.NotEmpty(t, capture)

	attest := workflow.Jobs["attest"]
	require.ElementsMatch(t, []string{"meta", "release"}, attest.Needs)
	require.Equal(t, "needs.release.outputs.published == 'success'", attest.If)
	require.Equal(t, map[string]string{
		"contents": "read", "id-token": "write", "attestations": "write",
	}, attest.Permissions)
	require.Len(t, attest.Steps, 2)
	check, sign := attest.Steps[0], attest.Steps[1]
	require.Equal(t, "${{ github.event.workflow_run.head_sha }}", check.Env["RELEASE_SHA"])
	require.Equal(t, "${{ fromJSON(needs.release.outputs.checksums) }}", check.Env["CHECKSUMS"])
	require.Regexp(t, "^actions/attest@[0-9a-f]{40}$", sign.Uses)
	require.False(t, check.ContinueOnError || sign.ContinueOnError)
	require.Equal(t, "https://github.com/superfly/flyctl/attestations/release/v1", sign.With["predicate-type"])
	t.Run("verify archives", func(t *testing.T) {
		checkReleaseArchives(t, capture, check.Run, sign.With)
	})
}

// Exercise the publisher's handoff and the signing job's checks without credentials.
func checkReleaseArchives(t *testing.T, capture, verify string, inputs map[string]string) {
	if runtime.GOOS == "windows" {
		t.Skip("the release job runs on Linux")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("release scripts require jq")
	}

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "dist"), 0o755))
	var lines, assets []string
	for i, suffix := range []string{
		"Linux_arm64.tar.gz", "Linux_x86_64.tar.gz", "macOS_arm64.tar.gz",
		"macOS_x86_64.tar.gz", "Windows_arm64.zip", "Windows_x86_64.zip",
	} {
		name := "flyctl_1.2.3_" + suffix
		lines = append(lines, fmt.Sprintf("%064x  %s\n", i, name))
		assets = append(assets, fmt.Sprintf(`{"name":"%s","digest":"sha256:%064x"}`, name, i))
	}
	manifest := strings.Join(lines, "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dist/flyctl_1.2.3_checksums.txt"), []byte(manifest), 0o600))
	gh := "#!/bin/sh\n" + `echo '{"assets":[` + strings.Join(assets, ",") + `]}'` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700))

	output := filepath.Join(dir, "output")
	run := func(script, input string) error {
		cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + dir + ":" + os.Getenv("PATH"), "GITHUB_OUTPUT=" + output,
			"GITHUB_REPOSITORY=superfly/flyctl", "VERSION=1.2.3", "TAG=v1.2.3",
			"CHECKSUMS=" + input, "GITHUB_SHA=publisher", "RELEASE_SHA=producer",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s", out)
		}

		return err
	}
	require.NoError(t, run(capture, ""))
	raw, err := os.ReadFile(output)
	require.NoError(t, err)
	var checksums string
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(string(raw), "checksums=")), &checksums))
	require.Equal(t, manifest, checksums)

	require.NoError(t, run(verify, checksums))
	subjects, err := os.ReadFile(filepath.Join(dir, inputs["subject-checksums"]))
	require.NoError(t, err)
	require.ElementsMatch(t, strings.Split(manifest, "\n"), strings.Split(string(subjects), "\n"))
	predicate, err := os.ReadFile(filepath.Join(dir, inputs["predicate-path"]))
	require.NoError(t, err)
	require.JSONEq(t, `{"tag":"v1.2.3","commit":"producer"}`, string(predicate))

	require.Error(t, run(verify, strings.Join(lines[1:], "")))
	require.Error(t, run(verify, strings.Replace(checksums, "0000", "abcd", 1)))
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

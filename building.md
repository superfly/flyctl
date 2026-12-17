# Building flyctl

## Notes on versioning

Stable releases are created automatically from `master`. To request a patch release manually, run `scripts/bump_version.sh`; it dispatches the trusted release workflow on `master`.

Prereleases and major or minor version bumps are not supported by this workflow.

## Verify a release archive

Before extracting a release, check its signed archive digest with [GitHub CLI](https://cli.github.com/manual/gh_attestation_verify).
Set `archive` to the downloaded file, `tag` to the expected tag (including `v`), and
`commit` to the full release commit SHA you trust. The publishing workflow can run
at a newer revision of master, so check the release commit in the signed statement.

```bash
set -eo pipefail
gh attestation verify "$archive" -R superfly/flyctl \
  --signer-workflow superfly/flyctl/.github/workflows/publish-release.yml \
  --source-ref refs/heads/master \
  --predicate-type https://github.com/superfly/flyctl/attestations/release/v1 \
  --format json |
  jq -e --arg tag "$tag" --arg commit "$commit" \
    'any(.[]; .verificationResult.statement.predicate | .tag == $tag and .commit == $commit)'
```

Wait for verification to succeed before using the archive. Attestations are created
after publication. Earlier releases may have none. If signing fails, maintainers
can rerun just the `attest` job in the original publish run. If the `release` job
failed to save its checksums, check the published release first. Rerunning that
job also reruns publication.

## Install logic

If the install.sh script is called as normal, then the latest release version is downloaded
If the install.sh script is called with prerel as a parameter, then the latest prerelease version is installed*

* if there is no current prerelease version available, the latest release version is installed. This allowes prerel users to be gently ushered back to the mainline releases.

## Update logic

If the version running is a release version, it will only notify of a new release release. Pre-releases will be ignored.
If the version running is a prerelease version, it will notify on any new prerelease *or* release. If a release has happened and a subsequent prerelease has followed, the upgrade prompt will suggest the latest prerelease.

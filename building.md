# Building flyctl

## Notes on versioning

Stable releases are created automatically from `master`. To request a patch release manually, run `scripts/bump_version.sh`; it dispatches the trusted release workflow on `master`.

Prereleases and major or minor version bumps are not supported by this workflow.


## Install logic

If the install.sh script is called as normal, then the latest release version is downloaded
If the install.sh script is called with prerel as a parameter, then the latest prerelease version is installed*

* if there is no current prerelease version available, the latest release version is installed. This allowes prerel users to be gently ushered back to the mainline releases.

## Update logic

If the version running is a release version, it will only notify of a new release release. Pre-releases will be ignored.
If the version running is a prerelease version, it will notify on any new prerelease *or* release. If a release has happened and a subsequent prerelease has followed, the upgrade prompt will suggest the latest prerelease.

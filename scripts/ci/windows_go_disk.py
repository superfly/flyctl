"""Prefer the exact Windows dependency disk, then a compatible master build."""
import base64
import json
import os
import re
import subprocess
import time
from pathlib import Path

IMAGE_SCRIPT = "scripts/ci/windows-go-image.ps1"
WORKFLOW = ".github/workflows/windows-go-image.yml"


def trusted(run, repo):
    return (
        run["path"] == WORKFLOW
        and run["event"] in ("push", "schedule")
        and run["conclusion"] == "success"
        and (run.get("head_repository") or {}).get("full_name") == repo
        and run["head_branch"] == "master"
    )


def pinned_go(mod):
    # A version range or a separate toolchain directive needs normal setup.
    if re.search(r"^[ \t]*toolchain\b", mod, re.MULTILINE):
        return None
    match = re.search(r"^go (\d+\.\d+\.\d+)$", mod, re.MULTILINE)
    return match and match[1]


def find_disk(repo, name, api, root=Path(".")):
    exact = api(f"actions/artifacts?name={name}&per_page=50")
    for artifact in exact["artifacts"]:
        source = artifact["workflow_run"]
        if artifact["expired"] or artifact["name"] != name or source["head_branch"] != "master":
            continue
        run = api(f"actions/runs/{source['id']}")
        if run["id"] == source["id"] and trusted(run, repo):
            return run["id"], name

    # A dependency update can reach CI before its image finishes building.
    # Only try the latest trusted producer. Go resolves the current checkout's
    # modules and rebuilds packages whose inputs changed.
    version = pinned_go((root / "go.mod").read_text(encoding="utf-8"))
    if not version:
        return None
    runs = api("actions/workflows/windows-go-image.yml/runs?branch=master&status=success&per_page=20")
    run = next((r for r in runs["workflow_runs"] if trusted(r, repo)), None)
    if not run:
        return None

    def source_file(path):
        data = api(f"contents/{path}?ref={run['head_sha']}")
        return base64.b64decode(data["content"]).decode().replace("\r\n", "\n")

    if pinned_go(source_file("go.mod")) != version:
        return None
    if source_file(IMAGE_SCRIPT) != (root / IMAGE_SCRIPT).read_text(encoding="utf-8"):
        return None

    artifacts = api(f"actions/runs/{run['id']}/artifacts?per_page=100")
    for artifact in artifacts["artifacts"]:
        if not artifact["expired"] and re.fullmatch(r"windows-go-disk-v2-x64-[0-9a-f]{64}", artifact["name"]):
            return run["id"], artifact["name"]
    return None


if __name__ == "__main__":
    repo = os.environ["GITHUB_REPOSITORY"]
    name = os.environ["DISK_NAME"]

    # Bound the whole lookup, including verification of older artifacts.
    deadline = time.monotonic() + 20

    def api(path):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("Windows dependency disk lookup timed out")
        return json.loads(subprocess.check_output(["gh", "api", f"repos/{repo}/{path}"], timeout=remaining))

    disk = find_disk(repo, name, api)
    if disk:
        run_id, selected = disk
        print(f"Using {'exact' if name == selected else 'compatible'} Windows dependency disk from run {run_id}")
        with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
            print(f"run_id={run_id}", file=output)
            print(f"name={selected}", file=output)

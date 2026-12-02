#!/usr/bin/env python3
"""tag.py VERSION [--dry-run]: tag the release VERSION in urbex-cli and
urbex once both release pull requests are merged (urbforge/urbex-cli#157).

The release pull requests are the ones prepare-release opens, on
docs/release-vVERSION in both repositories. They are tagged together, or
not at all: urbex's release links to the CLI's release of the same tag
and its docs install that version, so one tag without the other publishes
a broken pair. Before anything is tagged, in each repository:

- the release pull request is merged into main;
- the approver (APPROVER, default Teg79) approved it, on its last commit,
  and didn't take it back later (a change request or a dismissal);
- the tag doesn't exist, or exists on that merge commit already: a tag is
  never moved.

Then each merge commit gets the annotated tag vVERSION, urbex-cli's first.
A tag pushed with the release App's token starts the release workflows.
Run it again any time: a tag already on its merge commit is left as it is.

gh needs a token that may read both repositories' pull requests and write
their contents (the release GitHub App's, in the workflow). --dry-run
checks and says what it would tag, creating nothing.

Exit status: 0 tagged (or tagged already), 1 not tagged - a check failed,
or a release pull request isn't merged yet - 2 bad usage.
"""

import argparse
import json
import os
import re
import subprocess
import sys

REPOS = ["urbforge/urbex-cli", "urbforge/urbex"]
VERSION = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$")


class NotFound(Exception):
    pass


class Refused(Exception):
    """A reason not to tag: printed, and nothing is tagged."""


def gh_api(method, path, fields=None, paginate=False):
    """The GitHub API through gh: the JSON answer (a list for paginate)."""
    cmd = ["gh", "api", "-X", method, path]
    if paginate:
        cmd += ["--paginate", "--jq", ".[]"]
    for k, v in (fields or {}).items():
        cmd += ["-f", f"{k}={v}"]
    p = subprocess.run(cmd, capture_output=True, text=True)
    if p.returncode != 0:
        if "HTTP 404" in p.stderr:
            raise NotFound(path)
        raise RuntimeError(f"gh api {method} {path}: {p.stderr.strip()}")
    if paginate:
        return [json.loads(line) for line in p.stdout.splitlines() if line.strip()]
    return json.loads(p.stdout) if p.stdout.strip() else None


def release_pr(api, repo, version):
    """The merged release pull request of VERSION in repo."""
    branch = f"docs/release-v{version}"
    owner = repo.split("/")[0]
    prs = api("GET", f"repos/{repo}/pulls?state=all&base=main&head={owner}:{branch}&per_page=100", paginate=True)
    merged = [p for p in prs if p.get("merged_at")]
    if not merged:
        open_ = [p for p in prs if p.get("state") == "open"]
        if open_:
            raise Refused(f"{repo}: the release pull request {open_[0]['html_url']} isn't merged yet")
        raise Refused(f"{repo}: no pull request from {branch} into main")
    return max(merged, key=lambda p: p["merged_at"])


def approved_by(api, repo, pr, approver):
    """Refuse unless approver's last word on pr is an approval of its last commit."""
    reviews = api("GET", f"repos/{repo}/pulls/{pr['number']}/reviews?per_page=100", paginate=True)
    theirs = [
        r for r in reviews
        if (r.get("user") or {}).get("login", "").lower() == approver.lower()
        and r.get("state") in ("APPROVED", "CHANGES_REQUESTED", "DISMISSED")
    ]
    url = pr["html_url"]
    if not theirs:
        raise Refused(f"{repo}: {url} isn't approved by {approver}")
    last = theirs[-1]
    if last["state"] != "APPROVED":
        raise Refused(f"{repo}: {approver}'s last review of {url} is {last['state']}, not an approval")
    if last.get("commit_id") != pr["head"]["sha"]:
        raise Refused(
            f"{repo}: {approver} approved {url} on {last.get('commit_id', '?')[:7]}, "
            f"not on its last commit {pr['head']['sha'][:7]}"
        )


def tagged_commit(api, repo, tag):
    """The commit tag points to in repo, or None if there is no such tag."""
    try:
        obj = api("GET", f"repos/{repo}/git/ref/tags/{tag}")["object"]
    except NotFound:
        return None
    while obj["type"] == "tag":  # an annotated tag: its object
        obj = api("GET", f"repos/{repo}/git/tags/{obj['sha']}")["object"]
    return obj["sha"]


def plan(api, version, approver, repos=REPOS):
    """[(repo, merge commit, tagged already)] once every check passes."""
    tag = f"v{version}"
    out = []
    for repo in repos:
        pr = release_pr(api, repo, version)
        approved_by(api, repo, pr, approver)
        sha = pr["merge_commit_sha"]
        at = tagged_commit(api, repo, tag)
        if at is not None and at != sha:
            raise Refused(f"{repo}: {tag} exists on {at[:7]}, not on {pr['html_url']}'s merge commit {sha[:7]}: a tag is never moved")
        out.append((repo, sha, at is not None))
    return out


def create_tag(api, repo, tag, sha):
    obj = api("POST", f"repos/{repo}/git/tags", {"tag": tag, "message": tag, "object": sha, "type": "commit"})
    api("POST", f"repos/{repo}/git/refs", {"ref": f"refs/tags/{tag}", "sha": obj["sha"]})


def run(api, version, approver, dry_run=False, repos=REPOS, out=print):
    tag = f"v{version}"
    try:
        steps = plan(api, version, approver, repos)
    except Refused as e:
        out(f"Not tagged: {e}.")
        return 1
    for repo, sha, done in steps:
        if done:
            out(f"{repo}: {tag} is on {sha[:7]} already")
        elif dry_run:
            out(f"{repo}: would tag {sha[:7]} {tag}")
        else:
            create_tag(api, repo, tag, sha)
            out(f"{repo}: tagged {sha[:7]} {tag}")
    return 0


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("version", help="X.Y.Z or X.Y.Z-rc.N, with or without the v")
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args()
    version = args.version.removeprefix("v")
    if not VERSION.match(version):
        print(f"tag.py: {args.version!r} is not a release version X.Y.Z or X.Y.Z-rc.N", file=sys.stderr)
        return 2
    return run(gh_api, version, os.environ.get("APPROVER") or "Teg79", args.dry_run)


if __name__ == "__main__":
    sys.exit(main())

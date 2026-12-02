#!/usr/bin/env python3
"""Tests of tag.py (urbforge/urbex-cli#157). Run by 'mise run test'."""

import importlib.util
import os
import subprocess
import sys
import unittest

sys.dont_write_bytecode = True  # no __pycache__ next to the scripts
HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("tag", os.path.join(HERE, "tag.py"))
t = importlib.util.module_from_spec(spec)
spec.loader.exec_module(t)

CLI, DOCS = "urbforge/urbex-cli", "urbforge/urbex"


class FakeGitHub:
    """The API calls tag.py makes, on two repositories in memory."""

    def __init__(self):
        self.prs = {CLI: [], DOCS: []}
        self.reviews = {}  # (repo, number) -> [review]
        self.refs = {CLI: {}, DOCS: {}}  # tag -> {"type", "sha"}
        self.tag_objects = {}  # sha -> {"type", "sha"}
        self.posts = []

    def release(self, repo, number, head, merge, version="0.3.0", merged=True):
        self.prs[repo].append({
            "number": number,
            "html_url": f"https://github.com/{repo}/pull/{number}",
            "state": "closed" if merged else "open",
            "merged_at": "2026-12-01T10:00:00Z" if merged else None,
            "head": {"sha": head, "ref": f"docs/release-v{version}"},
            "merge_commit_sha": merge if merged else None,
        })
        self.reviews.setdefault((repo, number), [])

    def review(self, repo, number, login, state, commit):
        self.reviews[(repo, number)].append({"user": {"login": login}, "state": state, "commit_id": commit})

    def __call__(self, method, path, fields=None, paginate=False):
        repo = "/".join(path.split("/")[1:3])
        rest = path.split("/", 3)[3]
        if method == "GET" and rest.startswith("pulls?"):
            branch = rest.split("head=")[1].split("&")[0].split(":", 1)[1]
            return [p for p in self.prs[repo] if p["head"]["ref"] == branch]
        if method == "GET" and rest.startswith("pulls/"):
            return self.reviews[(repo, int(rest.split("/")[1]))]
        if method == "GET" and rest.startswith("git/ref/tags/"):
            tag = rest.removeprefix("git/ref/tags/")
            if tag not in self.refs[repo]:
                raise t.NotFound(path)
            return {"object": self.refs[repo][tag]}
        if method == "GET" and rest.startswith("git/tags/"):
            return {"object": self.tag_objects[rest.removeprefix("git/tags/")]}
        if method == "POST" and rest == "git/tags":
            sha = f"tagobj-{fields['tag']}-{repo}"
            self.tag_objects[sha] = {"type": fields["type"], "sha": fields["object"]}
            self.posts.append((repo, "tag", fields["tag"], fields["object"]))
            return {"sha": sha}
        if method == "POST" and rest == "git/refs":
            self.refs[repo][fields["ref"].removeprefix("refs/tags/")] = {"type": "tag", "sha": fields["sha"]}
            self.posts.append((repo, "ref", fields["ref"]))
            return {}
        raise AssertionError(f"unexpected call {method} {path}")


def both_approved():
    gh = FakeGitHub()
    gh.release(CLI, 200, "clihead", "climerge")
    gh.release(DOCS, 140, "docshead", "docsmerge")
    gh.review(CLI, 200, "stefanoghinelli", "APPROVED", "clihead")
    gh.review(CLI, 200, "Teg79", "APPROVED", "clihead")
    gh.review(DOCS, 140, "teg79", "APPROVED", "docshead")
    return gh


def run(gh, version="0.3.0", dry_run=False):
    lines = []
    rc = t.run(gh, version, "Teg79", dry_run, out=lines.append)
    return rc, "\n".join(lines)


class TagTest(unittest.TestCase):
    def tagged(self, gh, repo, tag="v0.3.0"):
        return t.tagged_commit(gh, repo, tag)

    def test_tags_both_merge_commits_cli_first(self):
        gh = both_approved()
        rc, out = run(gh)
        self.assertEqual(rc, 0, out)
        self.assertEqual(self.tagged(gh, CLI), "climerge")
        self.assertEqual(self.tagged(gh, DOCS), "docsmerge")
        self.assertEqual([p[0] for p in gh.posts], [CLI, CLI, DOCS, DOCS])
        self.assertEqual(gh.posts[0], (CLI, "tag", "v0.3.0", "climerge"))

    def test_rc_version(self):
        gh = FakeGitHub()
        gh.release(CLI, 1, "h1", "m1", version="0.3.0-rc.1")
        gh.release(DOCS, 2, "h2", "m2", version="0.3.0-rc.1")
        gh.review(CLI, 1, "Teg79", "APPROVED", "h1")
        gh.review(DOCS, 2, "Teg79", "APPROVED", "h2")
        rc, out = run(gh, "0.3.0-rc.1")
        self.assertEqual(rc, 0, out)
        self.assertEqual(self.tagged(gh, DOCS, "v0.3.0-rc.1"), "m2")

    def test_dry_run_creates_nothing(self):
        gh = both_approved()
        rc, out = run(gh, dry_run=True)
        self.assertEqual(rc, 0)
        self.assertIn("urbex-cli: would tag climerg v0.3.0", out)
        self.assertEqual(gh.posts, [])

    def test_approved_by_someone_else_tags_nothing(self):
        gh = FakeGitHub()
        gh.release(CLI, 200, "clihead", "climerge")
        gh.release(DOCS, 140, "docshead", "docsmerge")
        gh.review(CLI, 200, "stefanoghinelli", "APPROVED", "clihead")
        gh.review(DOCS, 140, "Teg79", "APPROVED", "docshead")
        rc, out = run(gh)
        self.assertEqual(rc, 1)
        self.assertIn("isn't approved by Teg79", out)
        self.assertEqual(gh.posts, [])

    def test_one_repo_failing_tags_neither(self):
        gh = both_approved()
        gh.reviews[(DOCS, 140)] = []  # urbex's isn't approved: urbex-cli isn't tagged either
        rc, out = run(gh)
        self.assertEqual(rc, 1)
        self.assertIn("urbforge/urbex:", out)
        self.assertEqual(gh.posts, [])

    def test_approval_of_an_older_commit(self):
        gh = both_approved()
        gh.reviews[(CLI, 200)] = [{"user": {"login": "Teg79"}, "state": "APPROVED", "commit_id": "oldhead"}]
        rc, out = run(gh)
        self.assertEqual(rc, 1)
        self.assertIn("not on its last commit", out)

    def test_approval_taken_back(self):
        gh = both_approved()
        gh.review(CLI, 200, "Teg79", "CHANGES_REQUESTED", "clihead")
        rc, out = run(gh)
        self.assertEqual(rc, 1)
        self.assertIn("CHANGES_REQUESTED", out)

    def test_a_comment_after_the_approval_keeps_it(self):
        gh = both_approved()
        gh.review(CLI, 200, "Teg79", "COMMENTED", "clihead")
        self.assertEqual(run(gh)[0], 0)

    def test_other_repo_not_merged_yet(self):
        gh = FakeGitHub()
        gh.release(CLI, 200, "clihead", "climerge")
        gh.review(CLI, 200, "Teg79", "APPROVED", "clihead")
        gh.release(DOCS, 140, "docshead", None, merged=False)
        rc, out = run(gh)
        self.assertEqual(rc, 1)
        self.assertIn("pull/140 isn't merged yet", out)
        self.assertEqual(gh.posts, [])

    def test_no_release_pull_request(self):
        gh = both_approved()
        gh.prs[DOCS] = []
        rc, out = run(gh)
        self.assertEqual(rc, 1)
        self.assertIn("no pull request from docs/release-v0.3.0", out)

    def test_run_again_leaves_the_tags(self):
        gh = both_approved()
        run(gh)
        gh.posts = []
        rc, out = run(gh)
        self.assertEqual(rc, 0)
        self.assertIn("urbex-cli: v0.3.0 is on climerg already", out)
        self.assertEqual(gh.posts, [])

    def test_half_done_run_finishes(self):
        gh = both_approved()
        gh.refs[CLI]["v0.3.0"] = {"type": "commit", "sha": "climerge"}  # a lightweight tag, there already
        rc, out = run(gh)
        self.assertEqual(rc, 0, out)
        self.assertEqual([p[0] for p in gh.posts], [DOCS, DOCS])

    def test_never_moves_a_tag(self):
        gh = both_approved()
        gh.tag_objects["old"] = {"type": "commit", "sha": "elsewhere"}
        gh.refs[DOCS]["v0.3.0"] = {"type": "tag", "sha": "old"}
        rc, out = run(gh)
        self.assertEqual(rc, 1)
        self.assertIn("a tag is never moved", out)
        self.assertEqual(gh.posts, [])

    def test_bad_version(self):
        p = subprocess.run([sys.executable, os.path.join(HERE, "tag.py"), "0.3", "--dry-run"], capture_output=True, text=True)
        self.assertEqual(p.returncode, 2)
        self.assertIn("is not a release version", p.stderr)


if __name__ == "__main__":
    unittest.main()

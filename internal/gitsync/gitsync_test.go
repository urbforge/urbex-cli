package gitsync

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestMain runs the tests with no git identity, whatever the machine's
// git configuration: user.useConfigOnly makes git refuse to guess one
// from the user and host names, as it can't on many servers and CI.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "gitsync-home")
	if err != nil {
		panic(err)
	}
	config := filepath.Join(home, "gitconfig")
	if err := os.WriteFile(config, []byte("[user]\n\tuseConfigOnly = true\n"), 0o644); err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("GIT_CONFIG_GLOBAL", config)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func TestCommitAllThenPush(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".terraform"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, ".terraform", "plugin"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "urbex.platform.yaml"), []byte("domain: example.com\n"), 0o644)

	committed, err := CommitAll(ctx, dir, "first")
	if err != nil {
		t.Fatalf("CommitAll: %v", err)
	}
	if !committed {
		t.Fatal("expected a first commit")
	}
	tracked, err := git(ctx, dir, nil, "ls-files")
	if err != nil {
		t.Fatal(err)
	}
	if tracked != ".gitignore\nurbex.platform.yaml" {
		t.Errorf("unexpected tracked files (.terraform/ must be ignored):\n%s", tracked)
	}

	committed, err = CommitAll(ctx, dir, "nothing changed")
	if err != nil {
		t.Fatalf("CommitAll: %v", err)
	}
	if committed {
		t.Error("expected no commit when nothing changed")
	}

	remote := t.TempDir()
	if _, err := git(ctx, remote, nil, "init", "-q", "--bare"); err != nil {
		t.Fatal(err)
	}
	if err := Push(ctx, dir, remote, "token", "HEAD:refs/heads/main"); err != nil {
		t.Fatalf("Push: %v", err)
	}
	head, err := HeadCommit(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	pushed, err := git(ctx, remote, nil, "rev-parse", "main")
	if err != nil {
		t.Fatal(err)
	}
	if pushed != head {
		t.Errorf("remote main = %s, want %s", pushed, head)
	}
}

func TestPull_RebasesLocalCommitsOntoOthersPushes(t *testing.T) {
	ctx := context.Background()
	mine, remote := divergedRepos(t, nil)
	if err := Pull(ctx, mine, remote, "token", "main"); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if err := Push(ctx, mine, remote, "token", "HEAD:refs/heads/main"); err != nil {
		t.Fatalf("Push after Pull must fast-forward: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(mine, "b")); string(data) != "2" {
		t.Error("expected their commit to be pulled")
	}
	if data, _ := os.ReadFile(filepath.Join(mine, "a")); string(data) != "uncommitted" {
		t.Error("uncommitted changes must survive a pull")
	}
}

// A configured identity is the one the rebased commits get.
func TestPull_KeepsAConfiguredIdentity(t *testing.T) {
	ctx := context.Background()
	mine, remote := divergedRepos(t, func(dir string) {
		git(ctx, dir, nil, "config", "user.name", "Ada")
		git(ctx, dir, nil, "config", "user.email", "ada@example.com")
	})
	if err := Pull(ctx, mine, remote, "token", "main"); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	committer, err := git(ctx, mine, nil, "log", "-1", "--format=%cn <%ce>")
	if err != nil {
		t.Fatal(err)
	}
	if committer != "Ada <ada@example.com>" {
		t.Errorf("rebased commit's committer = %q, want the configured identity", committer)
	}
}

// divergedRepos makes a bare remote and a local clone, mine, where both
// moved since mine last pulled: someone else (Komodo, say) pushed, while
// mine has a local commit and an uncommitted change. configure, if set,
// runs on mine before its first commit.
func divergedRepos(t *testing.T, configure func(dir string)) (mine, remote string) {
	t.Helper()
	ctx := context.Background()
	remote = t.TempDir()
	if _, err := git(ctx, remote, nil, "init", "-q", "--bare", "-b", "main"); err != nil {
		t.Fatal(err)
	}

	// A remote that doesn't have the branch yet is fine.
	mine = t.TempDir()
	if configure != nil {
		git(ctx, mine, nil, "init", "-q", "-b", "main")
		configure(mine)
	}
	os.WriteFile(filepath.Join(mine, "a"), []byte("1"), 0o644)
	if _, err := CommitAll(ctx, mine, "first"); err != nil {
		t.Fatal(err)
	}
	if err := Pull(ctx, mine, remote, "token", "main"); err != nil {
		t.Fatalf("Pull from an empty remote: %v", err)
	}
	if err := Push(ctx, mine, remote, "token", "HEAD:refs/heads/main"); err != nil {
		t.Fatal(err)
	}

	// Someone else - Komodo, say - pushes...
	theirs := t.TempDir()
	if _, err := git(ctx, theirs, nil, "clone", "-q", remote, "."); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(theirs, "b"), []byte("2"), 0o644)
	if _, err := CommitAll(ctx, theirs, "theirs"); err != nil {
		t.Fatal(err)
	}
	if err := Push(ctx, theirs, remote, "token", "HEAD:refs/heads/main"); err != nil {
		t.Fatal(err)
	}

	// ...while we commit locally, with an uncommitted change on top.
	os.WriteFile(filepath.Join(mine, "c"), []byte("3"), 0o644)
	if _, err := CommitAll(ctx, mine, "mine"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(mine, "a"), []byte("uncommitted"), 0o644)

	return mine, remote
}

func TestAdopt_TakesTheRemoteKeepsTheNewPlatformsFiles(t *testing.T) {
	ctx := context.Background()
	write := func(dir, p, s string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(dir, p string) string {
		data, _ := os.ReadFile(filepath.Join(dir, p))
		return string(data)
	}
	// The restored forge: the lost platform's repo.
	lost := t.TempDir()
	write(lost, "environments/prod/demo/urbex.yaml", "project: demo\n")
	write(lost, "terraform/base/terraform.tfstate", "old state")
	write(lost, "old-only", "x")
	if _, err := CommitAll(ctx, lost, "lost"); err != nil {
		t.Fatal(err)
	}
	remote := t.TempDir()
	git(ctx, remote, nil, "init", "-q", "--bare")
	if err := Push(ctx, lost, remote, "token", "HEAD:refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	// The new platform's working copy, unrelated history.
	dir := t.TempDir()
	write(dir, "terraform/base/terraform.tfstate", "new state")
	write(dir, "new-only", "y")
	if _, err := CommitAll(ctx, dir, "new"); err != nil {
		t.Fatal(err)
	}

	if err := Adopt(ctx, dir, remote, "token", "main", []string{"terraform/base/terraform.tfstate", "missing"}); err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if got := read(dir, "environments/prod/demo/urbex.yaml"); got != "project: demo\n" {
		t.Errorf("the restored repo's files should be there: %q", got)
	}
	if got := read(dir, "terraform/base/terraform.tfstate"); got != "new state" {
		t.Errorf("a kept file should be the new platform's: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "new-only")); !os.IsNotExist(err) {
		t.Error("the working copy's other files should be the restored repo's")
	}
	// What follows is a fast-forward of the restored history.
	if _, err := CommitAll(ctx, dir, "kept"); err != nil {
		t.Fatal(err)
	}
	if err := Push(ctx, dir, remote, "token", "HEAD:refs/heads/main"); err != nil {
		t.Fatalf("push after Adopt should fast-forward: %v", err)
	}
}

func TestClone_TakesTheRemoteBranch(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "urbex.platform.yaml"), []byte("name: urbex\n"), 0o644)
	if _, err := CommitAll(ctx, src, "lost"); err != nil {
		t.Fatal(err)
	}
	remote := t.TempDir()
	git(ctx, remote, nil, "init", "-q", "--bare")
	if err := Push(ctx, src, remote, "token", "HEAD:refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Clone(ctx, dir, remote, "token", "main"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "urbex.platform.yaml")); string(data) != "name: urbex\n" {
		t.Errorf("the branch's files should be there: %q", data)
	}
	if err := Clone(ctx, dir, remote, "token", "main"); err == nil {
		t.Error("a second Clone into a repo should fail")
	}
}

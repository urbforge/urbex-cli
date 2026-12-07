// Package gitsync runs the git operations urbex needs to keep Gitea the
// source of truth: committing the GitOps repo working directory after
// every change and pushing it, and creating an app repo's environment
// branch on Gitea so Komodo has something to build. See docs/decisions/0004-gitops-gitea-komodo.md and
// docs/decisions/0018-image-build-komodo-gitea-registry.md in
// urbforge/urbex.
package gitsync

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// gitignore lists paths in the GitOps repo that must never be committed:
// provider plugins downloaded by terraform init.
const gitignore = ".terraform/\n"

// CommitAll stages everything in dir and commits it with message, first
// running `git init` (branch main) and adding a .gitignore if dir isn't a
// repo yet. It returns false if there was nothing to commit.
func CommitAll(ctx context.Context, dir, message string) (bool, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
		if _, err := git(ctx, dir, nil, "init", "-q", "-b", "main"); err != nil {
			return false, err
		}
	}
	ignorePath := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignorePath); os.IsNotExist(err) {
		if err := os.WriteFile(ignorePath, []byte(gitignore), 0o644); err != nil {
			return false, err
		}
	}
	if _, err := git(ctx, dir, nil, "add", "-A"); err != nil {
		return false, err
	}
	if _, err := git(ctx, dir, nil, "diff", "--cached", "--quiet"); err == nil {
		return false, nil
	}
	args := append(identity(ctx, dir), "commit", "-q", "-m", message)
	if _, err := git(ctx, dir, nil, args...); err != nil {
		return false, err
	}
	return true, nil
}

// Push pushes refspecs from the repo in dir to remoteURL (an http(s)
// Gitea clone URL), authenticating with token. The token travels in an
// environment-provided http.extraHeader, so it never appears in the
// process list or in the repo's config.
func Push(ctx context.Context, dir, remoteURL, token string, refspecs ...string) error {
	args := append([]string{"push", "-q", remoteURL}, refspecs...)
	_, err := git(ctx, dir, authEnv(token), args...)
	return err
}

// authEnv authenticates git's http requests with token through an
// environment-provided http.extraHeader, so it never appears in the
// process list or in the repo's config.
func authEnv(token string) []string {
	auth := base64.StdEncoding.EncodeToString([]byte("urbex:" + token))
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + auth,
		"GIT_TERMINAL_PROMPT=0",
	}
}

// Pull rebases the repo at dir onto branch of remoteURL, so that local
// commits land on top of what others (people, Komodo) pushed meanwhile.
// Uncommitted changes are kept. A remote without that branch yet (a
// brand-new repo) is not an error.
func Pull(ctx context.Context, dir, remoteURL, token, branch string) error {
	if _, err := git(ctx, dir, authEnv(token), "fetch", "-q", remoteURL, branch); err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return nil
		}
		return err
	}
	// Rebasing rewrites commits (and autostash makes one): git needs an
	// identity for them.
	args := append(identity(ctx, dir), "rebase", "-q", "--autostash", "FETCH_HEAD")
	if _, err := git(ctx, dir, nil, args...); err != nil {
		_, _ = git(ctx, dir, nil, "rebase", "--abort")
		return fmt.Errorf("%w - resolve it in %s (git pull --rebase), then retry", err, dir)
	}
	return nil
}

// identity returns the git options that make commits in dir possible
// when no identity is configured - urbex <urbex@localhost> for whatever
// is missing - and none when git has one, which is then kept.
func identity(ctx context.Context, dir string) []string {
	var args []string
	if name, _ := git(ctx, dir, nil, "config", "user.name"); name == "" {
		args = append(args, "-c", "user.name=urbex")
	}
	if email, _ := git(ctx, dir, nil, "config", "user.email"); email == "" {
		args = append(args, "-c", "user.email=urbex@localhost")
	}
	return args
}

// HeadCommit returns the full SHA of HEAD in the repo at dir.
func HeadCommit(ctx context.Context, dir string) (string, error) {
	return git(ctx, dir, nil, "rev-parse", "HEAD")
}

func git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("git %s: %w: %s", subcommand(args), err, strings.TrimSpace(stderr.String()))
		}
		return "", fmt.Errorf("git %s: %w", subcommand(args), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// subcommand is the git command args run, past its -c options.
func subcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" {
			i++
			continue
		}
		return args[i]
	}
	return ""
}

// Adopt makes the repo in dir the branch of remoteURL, for urbex
// bootstrap --restore (urbforge/urbex-cli#123): a new platform's working
// copy takes the restored forge's history, keeping its own version of
// the files in keep (paths relative to dir) - what describes the new
// platform, not the lost one. The working copy's state is committed
// first, so that nothing is lost unrecorded; then dir is reset to the
// remote branch, and the kept files are written back, uncommitted.
func Adopt(ctx context.Context, dir, remoteURL, token, branch string, keep []string) error {
	kept := map[string][]byte{}
	for _, p := range keep {
		data, err := os.ReadFile(filepath.Join(dir, p))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		kept[p] = data
	}
	if _, err := CommitAll(ctx, dir, "urbex bootstrap --restore: the new platform, before the restored repo"); err != nil {
		return err
	}
	if _, err := git(ctx, dir, authEnv(token), "fetch", "-q", remoteURL, branch); err != nil {
		return fmt.Errorf("fetching the restored repo: %w", err)
	}
	if _, err := git(ctx, dir, nil, "reset", "-q", "--hard", "FETCH_HEAD"); err != nil {
		return err
	}
	for p, data := range kept {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, p), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Clone makes dir, with no repo yet, a copy of remoteURL's branch: urbex
// bootstrap --config after the platform's machines came back whole (from
// a PBS, urbforge/urbex-cli#123), when the working copy went with the
// old workspace. Files already in dir that the branch also has are
// replaced by the branch's.
func Clone(ctx context.Context, dir, remoteURL, token, branch string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return fmt.Errorf("%s is a git repo already", dir)
	}
	if _, err := git(ctx, dir, nil, "init", "-q", "-b", branch); err != nil {
		return err
	}
	if _, err := git(ctx, dir, authEnv(token), "fetch", "-q", remoteURL, branch); err != nil {
		return fmt.Errorf("fetching %s: %w", branch, err)
	}
	_, err := git(ctx, dir, nil, "reset", "-q", "--hard", "FETCH_HEAD")
	return err
}

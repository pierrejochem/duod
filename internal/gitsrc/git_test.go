package gitsrc

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/pierrejochem/duod/internal/runner"
)

func origin(t *testing.T, subject string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "-q", "--allow-empty", "-m", subject}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestFetchFollowsChangedURL(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	r := &Repo{URL: origin(t, "old repo"), Dir: filepath.Join(t.TempDir(), "m.git"), Runner: runner.Exec{}}
	if err := r.Fetch(ctx); err != nil {
		t.Fatal(err)
	}

	r.URL = origin(t, "new repo") // repoURL edited in the config
	if err := r.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := r.Resolve(ctx, "main", ".")
	if err != nil {
		t.Fatal(err)
	}
	if c.Subject != "new repo" {
		t.Fatalf("resolved %q, want the commit of the new repository", c.Subject)
	}
}

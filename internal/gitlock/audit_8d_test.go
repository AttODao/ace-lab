package gitlock_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/AttODao/ace-lab/internal/gitlock"
)

func TestResolveGitCommonDirRelativePath(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	if _, err := gitlock.RunGit(ctx, repo, nil, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	sub := filepath.Join(repo, "sub", "dir")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() {
		if chErr := os.Chdir(origWD); chErr != nil {
			t.Errorf("restore wd: %v", chErr)
		}
	})
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir repo: %v", err)
	}

	got, err := gitlock.ResolveGitCommonDir(ctx, filepath.Join("sub", "dir"))
	if err != nil {
		t.Fatalf("ResolveGitCommonDir(relative): %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("expected absolute path, got %q", got)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	if err != nil {
		t.Fatalf("eval want: %v", err)
	}
	gotEval, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatalf("eval got: %v", err)
	}
	if gotEval != want {
		t.Fatalf("ResolveGitCommonDir = %q, want %q", gotEval, want)
	}
}

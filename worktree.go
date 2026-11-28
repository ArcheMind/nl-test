package nltest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// withWorktree runs fn in a temporary detached git worktree of repoRoot.
func withWorktree(repoRoot, ruleID string, fn func(workDir string) error) error {
	parent, err := os.MkdirTemp("", "nl-test-wt-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(parent)

	safeID := strings.NewReplacer("/", "-", "\\", "-", " ", "-").Replace(ruleID)
	wtDir := filepath.Join(parent, safeID)

	addCmd := exec.Command("git", "worktree", "add", "--detach", wtDir, "HEAD")
	addCmd.Dir = repoRoot
	if out, err := addCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add: %w: %s", err, strings.TrimSpace(string(out)))
	}
	defer func() {
		rmCmd := exec.Command("git", "worktree", "remove", "--force", wtDir)
		rmCmd.Dir = repoRoot
		_ = rmCmd.Run()
	}()

	return fn(wtDir)
}

// withTempDir runs fn in a clean temporary directory.
func withTempDir(fn func(workDir string) error) error {
	dir, err := os.MkdirTemp("", "nl-test-tmp-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return fn(dir)
}

// gitChangedFiles returns slash-separated relative paths changed since baseRef
// (including uncommitted working-tree modifications).
func gitChangedFiles(repoRoot, baseRef string) ([]string, error) {
	seen := make(map[string]bool)
	addLines := func(out []byte) {
		for _, line := range strings.Split(string(out), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				seen[filepath.ToSlash(trimmed)] = true
			}
		}
	}

	if baseRef != "" {
		cmd := exec.Command("git", "diff", "--name-only", baseRef+"...HEAD")
		cmd.Dir = repoRoot
		out, err := cmd.Output()
		if err != nil {
			cmd2 := exec.Command("git", "diff", "--name-only", baseRef, "HEAD")
			cmd2.Dir = repoRoot
			out2, err2 := cmd2.Output()
			if err2 != nil {
				return nil, fmt.Errorf("git diff %s: %w", baseRef, err)
			}
			addLines(out2)
		} else {
			addLines(out)
		}
	}

	for _, args := range [][]string{
		{"diff", "--name-only"},
		{"diff", "--cached", "--name-only"},
		{"ls-files", "--others", "--exclude-standard"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoRoot
		if out, err := cmd.Output(); err == nil {
			addLines(out)
		}
	}

	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	return files, nil
}

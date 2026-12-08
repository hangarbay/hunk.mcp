package hunk

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ResolveRepository returns the working tree root for path so the poller can
// match Hunk sessions no matter which subdirectory the process started in. It
// falls back to the absolute directory when path is not inside a git work tree.
func ResolveRepository(path string) (string, error) {
	dir, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("repository path must be a directory: " + dir)
	}
	root, err := gitWorkTreeRoot(dir)
	if err != nil {
		return dir, nil
	}
	return root, nil
}

func gitWorkTreeRoot(dir string) (string, error) {
	output, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(string(output))
	if root == "" {
		return "", errors.New("git reported an empty work tree root")
	}
	return filepath.Abs(root)
}

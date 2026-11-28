package nltest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var defaultIgnoredDirs = map[string]bool{
	".git":         true,
	".nl-test":     true,
	".worktrees":   true,
	"node_modules": true,
	"bin":          true,
}

// FingerprintOptions controls how a test's input fingerprint is computed.
type FingerprintOptions struct {
	Agent string
	Model string
}

// FingerprintResult holds the computed SHA-256 fingerprint and matched files.
type FingerprintResult struct {
	Hash         string
	WatchedFiles []string
	ContextFiles []string
}

// Fingerprint computes a deterministic SHA-256 fingerprint for rule in repoRoot.
func Fingerprint(repoRoot string, rule Rule, opts FingerprintOptions) (FingerprintResult, error) {
	watched, err := collectMatchedFiles(repoRoot, rule.Watch, rule.Ignore)
	if err != nil {
		return FingerprintResult{}, err
	}
	var contextFiles []string
	if len(rule.Context) > 0 {
		contextFiles, err = collectMatchedFiles(repoRoot, rule.Context, nil)
		if err != nil {
			return FingerprintResult{}, err
		}
	}

	h := sha256.New()
	fmt.Fprintf(h, "rule-id:%s\n", rule.ID)
	fmt.Fprintf(h, "rule-sha:%s\n", rule.RawChecksum)
	fmt.Fprintf(h, "agent:%s\n", opts.Agent)
	fmt.Fprintf(h, "model:%s\n", opts.Model)

	for _, rel := range contextFiles {
		abs := filepath.Join(repoRoot, filepath.FromSlash(rel))
		fileHash, err := hashFile(abs)
		if err != nil {
			return FingerprintResult{}, err
		}
		fmt.Fprintf(h, "context:%s=%s\n", rel, fileHash)
	}
	for _, rel := range watched {
		abs := filepath.Join(repoRoot, filepath.FromSlash(rel))
		fileHash, err := hashFile(abs)
		if err != nil {
			return FingerprintResult{}, err
		}
		fmt.Fprintf(h, "watch:%s=%s\n", rel, fileHash)
	}

	return FingerprintResult{
		Hash:         hex.EncodeToString(h.Sum(nil)),
		WatchedFiles: watched,
		ContextFiles: contextFiles,
	}, nil
}

func collectMatchedFiles(repoRoot string, include, exclude []string) ([]string, error) {
	var matched []string
	err := filepath.WalkDir(repoRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != repoRoot && defaultIgnoredDirs[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, ".git/") {
			return nil
		}
		if matchAnyGlob(exclude, rel) {
			return nil
		}
		if matchAnyGlob(include, rel) {
			matched = append(matched, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(matched)
	return matched, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

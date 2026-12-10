package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnsureDataDirsCreatesLayout(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	uploadDir := filepath.Join(dataDir, "custom-uploads")

	if err := EnsureDataDirs(dataDir, uploadDir); err != nil {
		t.Fatalf("EnsureDataDirs: %v", err)
	}
	for _, dir := range []string{dataDir, filepath.Join(dataDir, "db"), filepath.Join(dataDir, "logs"), filepath.Join(dataDir, "uploads"), uploadDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
	}
}

func TestEnsureDataDirsRejectsNonDirectory(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.WriteFile(dataDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDataDirs(dataDir, ""); err == nil {
		t.Fatal("expected error when data dir is a regular file")
	}
}

func TestEnsureDataDirsReportsUnwritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX directory permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
	if err := EnsureDataDirs(dataDir, ""); err == nil {
		t.Fatal("expected error for read-only data dir")
	}
}

package unixsock_test

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/norman404/minerva/unixsock"
)

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func accepts(t *testing.T, path string) bool {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// CASE: First boot of a server, neither the socket nor its directory exist
// VALIDATES: The directory is private to the user, the socket is 0600 and accepts connections
func TestListen_ShouldCreatePrivateSocket_WhenNothingExists(t *testing.T) {
	// Arrange
	path := filepath.Join(tempDir(t), "run", "worker.sock")

	// Act
	listener, err := unixsock.Listen(path)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dirInfo, _ := os.Stat(filepath.Dir(path))
	sockInfo, _ := os.Stat(path)
	if dirInfo.Mode().Perm() != 0o700 || sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected dir 0700 and socket 0600, got %v and %v", dirInfo.Mode().Perm(), sockInfo.Mode().Perm())
	}
	if !accepts(t, path) {
		t.Fatal("socket does not accept connections")
	}
}

// CASE: The previous server was killed with SIGKILL and left its socket file behind
// VALIDATES: The stale socket is removed and the new one binds instead of failing with address in use
func TestListen_ShouldReplaceStaleSocket_WhenNoProcessListens(t *testing.T) {
	// Arrange
	path := filepath.Join(tempDir(t), "worker.sock")
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	_ = old.Close()

	// Act
	listener, err := unixsock.Listen(path)

	// Assert
	if err != nil {
		t.Fatalf("expected the stale socket to be replaced, got %v", err)
	}
	defer listener.Close()
	if !accepts(t, path) {
		t.Fatal("new socket does not accept connections")
	}
}

// CASE: A second server starts while the first one is still serving
// VALIDATES: Boot fails with ErrInUse and the running server keeps its socket
func TestListen_ShouldRefuse_WhenAnotherProcessListens(t *testing.T) {
	// Arrange
	path := filepath.Join(tempDir(t), "worker.sock")
	running, err := unixsock.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()

	// Act
	_, err = unixsock.Listen(path)

	// Assert
	if !errors.Is(err, unixsock.ErrInUse) {
		t.Fatalf("expected ErrInUse, got %v", err)
	}
	if !accepts(t, path) {
		t.Fatal("the running server lost its socket")
	}
}

// CASE: The socket path is misconfigured and points at a regular file
// VALIDATES: Boot fails and the file is never deleted
func TestListen_ShouldRefuseAndKeepFile_WhenPathIsNotASocket(t *testing.T) {
	// Arrange
	path := filepath.Join(tempDir(t), "go.mod")
	if err := os.WriteFile(path, []byte("module x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Act
	_, err := unixsock.Listen(path)

	// Assert
	if err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("expected a not-a-socket error, got %v", err)
	}
	if content, _ := os.ReadFile(path); string(content) != "module x" {
		t.Fatal("the file was modified")
	}
}

// CASE: The server shuts down gracefully
// VALIDATES: Closing the listener removes the socket file, so the next boot starts clean
func TestListen_ShouldRemoveSocketFile_WhenListenerCloses(t *testing.T) {
	// Arrange
	path := filepath.Join(tempDir(t), "worker.sock")
	listener, err := unixsock.Listen(path)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	_ = listener.Close()

	// Assert
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected the socket file to be gone, got %v", err)
	}
}

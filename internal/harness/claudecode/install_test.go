package claudecode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func releaseServer(t *testing.T, binary []byte, checksum string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/1.2.3/manifest.json":
			fmt.Fprintf(writer, `{"platforms":{"linux-x64":{"checksum":%q,"size":%d}}}`, checksum, len(binary))
		case "/1.2.3/linux-x64/claude":
			writer.Write(binary)
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func installer(t *testing.T, baseURL string) *Installer {
	return &Installer{
		Version: "1.2.3", Directory: t.TempDir(), BaseURL: baseURL, Platform: "linux-x64",
		Client: http.DefaultClient, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestInstallChecksTheManifest(t *testing.T) {
	binary := []byte("#!/bin/sh\necho claude\n")
	sum := sha256.Sum256(binary)
	current := installer(t, releaseServer(t, binary, hex.EncodeToString(sum[:])).URL)
	path, err := current.install(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(path)
	if err != nil || string(written) != string(binary) {
		t.Fatalf("installed %q, %v", written, err)
	}
}

func TestInstallRejectsAWrongChecksum(t *testing.T) {
	binary := []byte("tampered")
	current := installer(t, releaseServer(t, binary, hex.EncodeToString(make([]byte, 32))).URL)
	if _, err := current.install(context.Background()); err == nil {
		t.Fatal("a binary with a wrong checksum installed")
	}
	entries, _ := os.ReadDir(current.Directory)
	if len(entries) != 0 {
		t.Fatalf("left %d files after a failed install", len(entries))
	}
}

func TestValidateNeedsAnExactVersion(t *testing.T) {
	current := installer(t, "")
	current.Version = "latest"
	if current.Validate() == nil {
		t.Fatal("an unpinned version passed")
	}
}

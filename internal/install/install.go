// Package install downloads the official Claude Code binary of a pinned
// version from Anthropic's release server and checks it against the
// release manifest. The bridge image never contains Claude Code.
package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
)

// DefaultBaseURL is Anthropic's release server.
const DefaultBaseURL = "https://downloads.claude.ai/claude-code-releases"

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// State is the install progress.
type State string

// Install states.
const (
	Installing State = "installing"
	Ready      State = "ready"
	Failed     State = "failed"
)

// Installer keeps one Claude Code version installed.
type Installer struct {
	Version   string
	Directory string
	BaseURL   string
	Client    *http.Client
	Logger    *slog.Logger
	// Platform overrides the detected release build name.
	Platform string

	mutex   sync.Mutex
	state   State
	path    string
	message string
}

// Validate checks the configuration.
func (i *Installer) Validate() error {
	if !versionPattern.MatchString(i.Version) {
		return fmt.Errorf("claude version %q must be MAJOR.MINOR.PATCH", i.Version)
	}
	_, err := i.platform()
	return err
}

func (i *Installer) platform() (string, error) {
	if i.Platform != "" {
		return i.Platform, nil
	}
	return DetectPlatform()
}

// Status reports the state, the binary path when ready and the failure
// message when failed.
func (i *Installer) Status() (State, string, string) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if i.state == "" {
		return Installing, "", ""
	}
	return i.state, i.path, i.message
}

// Path returns the binary, or a NotReady failure until it is installed.
func (i *Installer) Path() (string, error) {
	state, path, message := i.Status()
	switch state {
	case Ready:
		return path, nil
	case Failed:
		return "", failure.New(failure.NotReady, "Claude Code %s failed to install: %s", i.Version, message)
	default:
		return "", failure.New(failure.NotReady, "Claude Code %s is installing", i.Version)
	}
}

// Run installs the binary and retries every minute after a failure.
func (i *Installer) Run(ctx context.Context) {
	for {
		path, err := i.install(ctx)
		i.mutex.Lock()
		if err == nil {
			i.state, i.path, i.message = Ready, path, ""
		} else {
			i.state, i.message = Failed, err.Error()
		}
		i.mutex.Unlock()
		if err == nil {
			i.Logger.Info("claude code ready", "version", i.Version, "path", path)
			return
		}
		i.Logger.Error("claude code install failed", "version", i.Version, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func (i *Installer) install(ctx context.Context) (string, error) {
	platform, err := i.platform()
	if err != nil {
		return "", err
	}
	target := filepath.Join(i.Directory, "claude-"+i.Version)
	if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
		return target, nil
	}
	entry, err := i.manifestEntry(ctx, platform)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(i.Directory, 0o755); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(i.Directory, "claude-download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(temporary.Name())
	digest, size, err := i.download(ctx, i.BaseURL+"/"+i.Version+"/"+platform+"/claude", temporary)
	closeErr := temporary.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if digest != entry.Checksum {
		return "", fmt.Errorf("checksum mismatch: manifest %s, download %s", entry.Checksum, digest)
	}
	if entry.Size > 0 && size != entry.Size {
		return "", fmt.Errorf("size mismatch: manifest %d, download %d", entry.Size, size)
	}
	if err := os.Chmod(temporary.Name(), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(temporary.Name(), target); err != nil {
		return "", err
	}
	return target, nil
}

type manifestEntry struct {
	Checksum string `json:"checksum"`
	Size     int64  `json:"size"`
}

func (i *Installer) manifestEntry(ctx context.Context, platform string) (manifestEntry, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, i.BaseURL+"/"+i.Version+"/manifest.json", nil)
	if err != nil {
		return manifestEntry{}, err
	}
	response, err := i.Client.Do(request)
	if err != nil {
		return manifestEntry{}, fmt.Errorf("fetch manifest: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return manifestEntry{}, fmt.Errorf("fetch manifest: status %d", response.StatusCode)
	}
	var manifest struct {
		Platforms map[string]manifestEntry `json:"platforms"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&manifest); err != nil {
		return manifestEntry{}, fmt.Errorf("decode manifest: %w", err)
	}
	entry, found := manifest.Platforms[platform]
	if !found || len(entry.Checksum) != 64 {
		return manifestEntry{}, fmt.Errorf("manifest has no checksum for %s", platform)
	}
	return entry, nil
}

func (i *Installer) download(ctx context.Context, url string, destination io.Writer) (string, int64, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, err
	}
	response, err := i.Client.Do(request)
	if err != nil {
		return "", 0, fmt.Errorf("download: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("download: status %d", response.StatusCode)
	}
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(destination, digest), response.Body)
	if err != nil {
		return "", 0, fmt.Errorf("download: %w", err)
	}
	return hex.EncodeToString(digest.Sum(nil)), size, nil
}

// DetectPlatform names the release build for this machine. The image uses
// glibc.
func DetectPlatform() (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("claude code install supports linux only, not %s", runtime.GOOS)
	}
	switch runtime.GOARCH {
	case "amd64":
		return "linux-x64", nil
	case "arm64":
		return "linux-arm64", nil
	default:
		return "", fmt.Errorf("no claude code build for %s", runtime.GOARCH)
	}
}

package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/aliasproject/ingot/internal/utils"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/aliasproject/ingot/internal/config"
)

// Release contains minimal update information
type Release struct {
	Version   string            `json:"version"`
	Date      string            `json:"date"`
	Notes     string            `json:"notes"`
	Critical  bool              `json:"critical"`
	Downloads map[string]Binary `json:"downloads"`
}

// Binary contains download information for a specific platform
type Binary struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// GitHubRelease represents a GitHub release
type GitHubRelease struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
	Assets      []struct {
		ID                 int64  `json:"id"`
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Size               int64  `json:"size"`
	} `json:"assets"`
}

// Updater handles self-updates
type Updater struct {
	httpClient  *http.Client
	githubToken string
	githubRepo  string
}

// New creates a new updater instance
func New() *Updater {
	// Get GitHub configuration
	githubRepo := os.Getenv("INGOT_GITHUB_REPO")
	if githubRepo == "" {
		githubRepo = "aliasproject/ingot" // default repo
	}

	return &Updater{
		httpClient: &http.Client{Timeout: 30 * time.Second},
		githubRepo: githubRepo,
	}
}

// CheckForUpdate checks if a new version is available. Releases are
// published to GitHub directly (see scripts/release.sh); a GitHub token is
// used when one is available, which also raises the API rate limit.
func (u *Updater) CheckForUpdate() (*Release, bool, error) {
	release, err := u.fetchLatestGitHubRelease()
	if err != nil {
		return nil, false, err
	}

	isNewer := compareVersions(release.Version, config.Version) > 0
	return release, isNewer, nil
}

// Update performs the self-update. It returns the path the new binary was
// installed at, or "" when there was nothing to install.
func (u *Updater) Update(force bool) (string, error) {
	if err := config.RefuseHostChange("update"); err != nil {
		return "", err
	}
	// Check for updates
	release, isNewer, err := u.CheckForUpdate()
	if err != nil {
		return "", fmt.Errorf("failed to check for updates: %w", err)
	}

	if !isNewer && !force {
		fmt.Printf("Already running the latest version (v%s)\n", config.Version)
		return "", nil
	}

	// Get binary for current platform
	platform := fmt.Sprintf("%s_%s", runtime.GOOS, runtime.GOARCH)
	binary, ok := release.Downloads[platform]
	if !ok {
		return "", fmt.Errorf("no binary available for %s", platform)
	}

	// Show update info
	if release.Critical {
		fmt.Println(utils.Colorize("[WARNING]", utils.ColorYellow) + " This is a critical security update")
	}
	if release.Notes != "" {
		fmt.Printf("\nRelease notes:\n%s\n", release.Notes)
	}

	// Download and replace
	fmt.Printf("\nDownloading update (%.1f MB)...\n", float64(binary.Size)/(1024*1024))
	return u.performUpdate(&binary)
}

// SetGitHubToken sets an optional GitHub token for release requests, which
// raises the API rate limit
func (u *Updater) SetGitHubToken(token string) {
	u.githubToken = token
}

// fetchLatestGitHubRelease fetches the latest release from GitHub
func (u *Updater) fetchLatestGitHubRelease() (*Release, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", u.githubRepo)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	if u.githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.githubToken)
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := u.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// GitHub rejects an expired or revoked token with 401 even for a public
	// repo. The token is optional here, so drop it (for the asset download
	// too) and ask again without it.
	if resp.StatusCode == http.StatusUnauthorized && u.githubToken != "" {
		fmt.Println("GitHub rejected GITHUB_TOKEN, checking without it...")
		u.githubToken = ""
		return u.fetchLatestGitHubRelease()
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch GitHub release: %s", resp.Status)
	}

	var githubRelease GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&githubRelease); err != nil {
		return nil, err
	}

	// Skip drafts and prereleases
	if githubRelease.Draft || githubRelease.Prerelease {
		return nil, fmt.Errorf("latest release is a draft or prerelease")
	}

	// Convert GitHub release to our Release format
	release := &Release{
		Version:   strings.TrimPrefix(githubRelease.TagName, "v"),
		Date:      githubRelease.PublishedAt,
		Notes:     githubRelease.Body,
		Critical:  strings.Contains(strings.ToLower(githubRelease.Body), "critical") || strings.Contains(strings.ToLower(githubRelease.Body), "security"),
		Downloads: make(map[string]Binary),
	}

	// Map assets to downloads
	for _, asset := range githubRelease.Assets {
		platform := u.detectPlatformFromAssetName(asset.Name)
		if platform != "" {
			// The API endpoint works for public and private repos alike
			// (a direct browser_download_url needs no auth, but 404s on a
			// private repo)
			apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/%d", u.githubRepo, asset.ID)
			release.Downloads[platform] = Binary{
				URL:  apiURL,
				Size: asset.Size,
			}
		}
	}

	// If no platform-specific assets found but there's a generic binary, use it for current platform
	if len(release.Downloads) == 0 && len(githubRelease.Assets) > 0 {
		currentPlatform := fmt.Sprintf("%s_%s", runtime.GOOS, runtime.GOARCH)

		// Use the first asset as a fallback
		asset := githubRelease.Assets[0]
		apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/%d", u.githubRepo, asset.ID)
		release.Downloads[currentPlatform] = Binary{
			URL:  apiURL,
			Size: asset.Size,
		}
	}
	return release, nil
}

// detectPlatformFromAssetName detects platform from asset filename
func (u *Updater) detectPlatformFromAssetName(filename string) string {
	original := filename
	filename = strings.ToLower(filename)

	// Exact platform patterns
	platforms := map[string]string{
		"linux_amd64":   "linux_amd64",
		"linux-amd64":   "linux_amd64",
		"linux_arm64":   "linux_arm64",
		"linux-arm64":   "linux_arm64",
		"darwin_amd64":  "darwin_amd64",
		"darwin-amd64":  "darwin_amd64",
		"darwin_arm64":  "darwin_arm64",
		"darwin-arm64":  "darwin_arm64",
		"windows_amd64": "windows_amd64",
		"windows-amd64": "windows_amd64",
		"macos_amd64":   "darwin_amd64",
		"macos-amd64":   "darwin_amd64",
		"macos_arm64":   "darwin_arm64",
		"macos-arm64":   "darwin_arm64",
	}

	// Check exact patterns first
	for pattern, platform := range platforms {
		if strings.Contains(filename, pattern) {
			return platform
		}
	}

	// Fallback detection for less specific names
	if strings.Contains(filename, "linux") {
		if strings.Contains(filename, "arm64") || strings.Contains(filename, "aarch64") {
			return "linux_arm64"
		}
		return "linux_amd64"
	}

	if strings.Contains(filename, "darwin") || strings.Contains(filename, "macos") {
		if strings.Contains(filename, "arm64") || strings.Contains(filename, "aarch64") {
			return "darwin_arm64"
		}
		return "darwin_amd64"
	}

	if strings.Contains(filename, "windows") || strings.Contains(filename, ".exe") {
		if strings.Contains(filename, "arm64") {
			return "windows_arm64"
		}
		return "windows_amd64"
	}

	// If filename is just "ingot" or similar generic name, return empty
	// The caller will handle this case by using it as fallback for current platform
	if filename == "ingot" || filename == original {
		return ""
	}

	return ""
}

// performUpdate downloads and replaces the binary, and returns the path it
// replaced.
func (u *Updater) performUpdate(binary *Binary) (string, error) {
	// Create temp file
	tmpFile, err := os.CreateTemp("", "ingot-update-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	// Download binary
	if err := u.downloadFile(binary.URL, tmpFile, binary.SHA256, binary.Size); err != nil {
		tmpFile.Close()
		return "", fmt.Errorf("download failed: %w", err)
	}
	tmpFile.Close()

	// Make executable
	if err := os.Chmod(tmpPath, 0755); err != nil {
		return "", fmt.Errorf("failed to set permissions: %w", err)
	}

	// Get current binary path
	execPath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("failed to get executable path: %w", err)
	}

	// Resolve symlinks
	realPath, err := filepath.EvalSymlinks(execPath)
	if err != nil {
		realPath = execPath
	}

	// Try to replace binary
	if err := u.replaceBinary(tmpPath, realPath); err != nil {
		return "", fmt.Errorf("failed to replace binary: %w", err)
	}

	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Update complete! The new version is now active.")
	return realPath, nil
}

// replaceBinary handles replacing the binary with proper permission handling.
// realPath is very often the binary currently executing this very code (a
// self-update), and Linux refuses to open a running executable for in-place
// writing (ETXTBSY) regardless of permissions or privilege level - even
// root hits it. rename() never has that problem: it only swaps a directory
// entry, so it works even while the old inode is still executing. Every path
// here is built around that: write to a new file, then rename it over the
// target, never open the target itself for writing.
func (u *Updater) replaceBinary(tmpPath, realPath string) error {
	// Same-filesystem rename directly - the common case when tmpPath was
	// staged into realPath's own directory (see performUpdate).
	if err := os.Rename(tmpPath, realPath); err == nil {
		return nil
	}

	// Different filesystem (or tmpPath wasn't staged there). Copy into a
	// new, not-yet-existing file in the target's own directory - this never
	// opens realPath, so it can't hit ETXTBSY, and it surfaces a real
	// permission error if we can't write there at all - then rename that
	// over realPath, which is guaranteed same-filesystem and therefore safe
	// even though realPath may still be executing.
	stagedPath := filepath.Join(filepath.Dir(realPath), ".ingot-update-staged")
	defer os.Remove(stagedPath) // no-op once the rename below succeeds

	if err := copyFile(tmpPath, stagedPath); err != nil {
		if os.IsPermission(err) && u.isSystemInstall(realPath) {
			fmt.Printf(utils.Colorize("[AUTH]", utils.ColorBlue)+" Ingot is installed system-wide at %s\n", realPath)
			fmt.Printf("   Requesting administrator privileges to update...\n")

			return u.updateWithSudo(tmpPath, realPath)
		}
		return fmt.Errorf("permission denied updating binary at %s", realPath)
	}

	if err := os.Rename(stagedPath, realPath); err != nil {
		return fmt.Errorf("failed to finalize update: %w", err)
	}

	return nil
}

// isSystemInstall checks if the binary is in a system directory
func (u *Updater) isSystemInstall(path string) bool {
	systemPaths := []string{"/usr/local/bin", "/usr/bin", "/bin", "/opt"}
	for _, sysPath := range systemPaths {
		if strings.HasPrefix(path, sysPath) {
			return true
		}
	}
	return false
}

// updateWithSudo updates the binary using elevated permissions. Stages into
// a new file in realPath's own directory first, then renames it over the
// target, for the same reason replaceBinary does: `sudo cp` writing
// realPath in place would hit ETXTBSY on a running binary just as surely as
// an unprivileged copy would - sudo grants permission, not an exemption
// from that kernel restriction - so root has to sidestep it too, not just
// power through it.
func (u *Updater) updateWithSudo(tmpPath, realPath string) error {
	if runtime.GOOS == "windows" {
		return u.updateWithWindowsElevation(tmpPath, realPath)
	}

	stagedPath := filepath.Join(filepath.Dir(realPath), ".ingot-update-staged")

	cmd := exec.Command("sudo", "cp", tmpPath, stagedPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sudo update failed: %w", err)
	}

	// Make sure the binary is executable
	chmodCmd := exec.Command("sudo", "chmod", "755", stagedPath)
	if err := chmodCmd.Run(); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Could not set executable permissions: %v\n", err)
	}

	if err := exec.Command("sudo", "mv", stagedPath, realPath).Run(); err != nil {
		exec.Command("sudo", "rm", "-f", stagedPath).Run()
		return fmt.Errorf("sudo rename failed: %w", err)
	}

	return nil
}

// updateWithWindowsElevation updates the binary on Windows with UAC elevation
func (u *Updater) updateWithWindowsElevation(tmpPath, realPath string) error {
	// Create a PowerShell script to copy the file with elevation
	script := fmt.Sprintf(`
		if (-NOT ([Security.Principal.WindowsPrincipal] [Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole] "Administrator")) {
			$arguments = "& { Copy-Item '%s' '%s' -Force }"
			Start-Process powershell -Verb runAs -ArgumentList $arguments -Wait
		} else {
			Copy-Item '%s' '%s' -Force
		}
	`, tmpPath, realPath, tmpPath, realPath)

	cmd := exec.Command("powershell", "-Command", script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Windows elevation update failed: %w", err)
	}

	return nil
}

// downloadFile downloads a file and verifies its checksum
func (u *Updater) downloadFile(url string, dest *os.File, expectedSHA256 string, expectedSize int64) error {

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}

	// Release assets are fetched through the GitHub API endpoint, which
	// returns the asset's JSON metadata instead of the binary unless asked
	// for application/octet-stream - with or without a token. Without this,
	// an unauthenticated update would install that JSON as the binary.
	if strings.Contains(url, "api.github.com") {
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("User-Agent", "ingot-updater")
		if u.githubToken != "" {
			req.Header.Set("Authorization", "token "+u.githubToken)
		}
	}

	resp, err := u.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: %s", resp.Status)
	}

	// Create hash writer
	hasher := sha256.New()
	writer := io.MultiWriter(dest, hasher)

	// Download with progress
	written, err := io.Copy(writer, resp.Body)
	if err != nil {
		return err
	}

	// GitHub releases carry no checksum, so the size the release reported
	// is what catches a 200 that isn't the binary (e.g. JSON metadata)
	// before it replaces the installed one.
	if expectedSize > 0 && written != expectedSize {
		return fmt.Errorf("download size mismatch (expected %d bytes, got %d)", expectedSize, written)
	}

	// Verify checksum
	actualSHA256 := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA256 != "" && actualSHA256 != expectedSHA256 {
		return fmt.Errorf("checksum mismatch (expected %s, got %s)", expectedSHA256, actualSHA256)
	}

	fmt.Printf("Downloaded %d bytes\n", written)
	return nil
}

// copyFile copies a file from src to dst
func copyFile(src, dst string) error {
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()

	destination, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer destination.Close()

	if _, err := io.Copy(destination, source); err != nil {
		return err
	}

	// Copy permissions
	info, err := os.Stat(src)
	if err != nil {
		return err
	}

	return os.Chmod(dst, info.Mode())
}

// compareVersions compares two semantic versions
// Returns: -1 if v1 < v2, 0 if v1 == v2, 1 if v1 > v2
func compareVersions(v1, v2 string) int {
	// Strip 'v' prefix
	v1 = strings.TrimPrefix(v1, "v")
	v2 = strings.TrimPrefix(v2, "v")

	// Split versions
	parts1 := strings.Split(v1, ".")
	parts2 := strings.Split(v2, ".")

	// Compare each part
	for i := 0; i < 3; i++ {
		var p1, p2 int

		if i < len(parts1) {
			fmt.Sscanf(parts1[i], "%d", &p1)
		}
		if i < len(parts2) {
			fmt.Sscanf(parts2[i], "%d", &p2)
		}

		if p1 < p2 {
			return -1
		}
		if p1 > p2 {
			return 1
		}
	}

	return 0
}

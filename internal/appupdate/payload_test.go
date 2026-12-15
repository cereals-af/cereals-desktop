package appupdate

import (
	"debug/pe"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cereals-af/cereals-desktop/internal/buildinfo"
	"github.com/wailsapp/wails/v3/pkg/updater"
	"github.com/wailsapp/wails/v3/pkg/updater/providers/github"
)

// TestPackagedUpdates feeds the release artifacts to Wails without publishing
// anything or swapping the running application. Run with task updates:verify.
func TestPackagedUpdates(t *testing.T) {
	dir := os.Getenv("CEREALS_UPDATE_DIR")
	if dir == "" {
		t.Skip("requires packaged updates")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir(dir))))
	mux.HandleFunc("/repos/"+Repository+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		var assets []map[string]string
		for _, entry := range entries {
			assets = append(assets, map[string]string{
				"name": entry.Name(), "browser_download_url": "http://" + r.Host + "/assets/" + entry.Name(),
			})
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"tag_name": "v" + buildinfo.Version, "assets": assets}); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	p, err := github.New(github.Config{
		Repository: Repository, BaseURL: server.URL, HTTPClient: server.Client(),
		ChecksumAsset: "SHA256SUMS", AssetMatcher: matchAsset,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct{ platform, arch string }{{"darwin", runtime.GOARCH}, {"windows", "amd64"}} {
		t.Run(target.platform+"-"+target.arch, func(t *testing.T) {
			u := updater.New(headlessHost{})
			if err := u.Init(updater.Config{
				CurrentVersion: "1.0.0", Platform: target.platform, Arch: target.arch,
				Providers: []updater.Provider{verifiedProvider{p}}, Window: updater.WindowNone,
			}); err != nil {
				t.Fatal(err)
			}
			if err := u.CheckAndInstall(t.Context()); err != nil || u.State() != updater.StateReady {
				t.Fatalf("could not stage %s: state=%s err=%v", buildinfo.Version, u.State(), err)
			}
			path := u.DownloadedPath()
			stage := filepath.Dir(path)
			if !strings.HasPrefix(filepath.Base(stage), "wails-update-") {
				t.Fatalf("unexpected staging path %q", path)
			}
			defer os.RemoveAll(stage)
			if target.platform == "windows" {
				f, err := pe.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || filepath.Base(path) != "cereals-"+buildinfo.Version+"-update-windows-amd64.exe" {
					t.Fatalf("unexpected Windows update %s (machine %#x)", path, f.Machine)
				}
				return
			}
			if filepath.Base(path) != "cereals.app" {
				t.Fatalf("expected a single cereals.app, got %s", path)
			}
			bin, err := os.Stat(filepath.Join(path, "Contents", "MacOS", "cereals"))
			if err != nil || !bin.Mode().IsRegular() || bin.Mode()&0111 == 0 {
				t.Fatalf("missing or non-executable staged program: %v", err)
			}
			if out, err := exec.CommandContext(t.Context(), "codesign", "--verify", "--deep", "--strict", path).CombinedOutput(); err != nil {
				t.Fatalf("invalid staged application: %v %s", err, out)
			}
			plist := filepath.Join(path, "Contents", "Info.plist")
			version, err := exec.CommandContext(t.Context(), "plutil", "-extract", "CFBundleShortVersionString", "raw", plist).Output()
			if err != nil || strings.TrimSpace(string(version)) != buildinfo.Version {
				t.Fatalf("staged version %q, expected %s: %v", version, buildinfo.Version, err)
			}
		})
	}
}

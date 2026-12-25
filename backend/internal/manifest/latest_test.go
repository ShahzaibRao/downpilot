package manifest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	rt "github.com/ShahzaibRao/downpilot/backend/internal/runtime"
)

// mockUpstream serves fake GitHub latest-release + checksum endpoints.
// tags maps repo -> latest tag; sums is the SHA2-256SUMS body ("" = 404).
func mockUpstream(t *testing.T, tags map[string]string, sums string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		// /repos/{owner}/{repo}/releases/latest
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 5 || parts[3] != "releases" || parts[4] != "latest" {
			http.NotFound(w, r)
			return
		}
		repo := parts[1] + "/" + parts[2]
		tag, ok := tags[repo]
		if !ok {
			http.Error(w, "no release", http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"tag_name": %q}`, tag)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// /{owner}/{repo}/releases/download/{tag}/{file}
		if strings.HasSuffix(r.URL.Path, "/SHA2-256SUMS") {
			if sums == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, sums)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".sha256sum") {
			fmt.Fprint(w, strings.Repeat("a", 64)+"  asset.zip\n")
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func stubInstalled(versions map[rt.Kind]rt.Result) func(rt.Kind, string) rt.Result {
	return func(kind rt.Kind, _ string) rt.Result {
		if r, ok := versions[kind]; ok {
			return r
		}
		return rt.Result{Kind: string(kind), Found: false}
	}
}

func TestUpdateYtDlpNewerWithChecksum(t *testing.T) {
	sums := strings.Repeat("b", 64) + "  yt-dlp_linux\n" + strings.Repeat("c", 64) + "  yt-dlp.exe\n"
	srv := mockUpstream(t, map[string]string{"yt-dlp/yt-dlp-nightly-builds": "2026.12.22.232701"}, sums)
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(map[rt.Kind]rt.Result{
			rt.KindYtDlp: {Kind: "yt-dlp", Found: true, Version: "2026.10.10.233141", Source: "managed", Managed: true},
		}),
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"yt-dlp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || len(notes) != 1 || notes[0].Action != "update" {
		t.Fatalf("tasks=%v notes=%v", tasks, notes)
	}
	if !strings.HasSuffix(tasks[0].URL, "/yt-dlp/yt-dlp-nightly-builds/releases/download/2026.12.22.232701/yt-dlp.exe") {
		t.Errorf("unexpected URL: %s", tasks[0].URL)
	}
	if tasks[0].SHA256 != strings.Repeat("c", 64) {
		t.Errorf("checksum not taken from SHA2-256SUMS: %q", tasks[0].SHA256)
	}
}

func TestUpdateAlreadyLatestSkips(t *testing.T) {
	srv := mockUpstream(t, map[string]string{"gdl-org/builds": "2026.12.25"}, "")
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(map[rt.Kind]rt.Result{
			rt.KindGalleryDl: {Kind: "gallery-dl", Found: true, Version: "2026.12.25", Source: "managed", Managed: true},
		}),
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"gallery-dl"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 || len(notes) != 1 || notes[0].Action != "up-to-date" {
		t.Fatalf("tasks=%v notes=%v", tasks, notes)
	}
}

func TestUpdateGalleryDlNoChecksum(t *testing.T) {
	srv := mockUpstream(t, map[string]string{"gdl-org/builds": "2026.12.25"}, "")
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(map[rt.Kind]rt.Result{
			rt.KindGalleryDl: {Kind: "gallery-dl", Found: true, Version: "2026.10.17", Source: "managed", Managed: true},
		}),
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"gallery-dl"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || notes[0].Action != "update" {
		t.Fatalf("tasks=%v notes=%v", tasks, notes)
	}
	if tasks[0].SHA256 != "" {
		t.Errorf("gallery-dl publishes no checksum; SHA must stay empty, got %q", tasks[0].SHA256)
	}
	if !strings.HasSuffix(tasks[0].URL, "/releases/download/2026.12.25/gallery-dl_windows.exe") {
		t.Errorf("unexpected URL: %s", tasks[0].URL)
	}
}

func TestUpdateManualUntouched(t *testing.T) {
	srv := mockUpstream(t, map[string]string{"yt-dlp/yt-dlp-nightly-builds": "2026.12.22.232701"}, "")
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(map[rt.Kind]rt.Result{
			rt.KindYtDlp: {Kind: "yt-dlp", Found: true, Version: "2020.01.01", Source: "manual"},
		}),
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"yt-dlp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 || notes[0].Action != "skip-manual" {
		t.Fatalf("tasks=%v notes=%v", tasks, notes)
	}
}

func TestUpdateLookupFailsMissingFallsBackToPinned(t *testing.T) {
	srv := mockUpstream(t, map[string]string{}, "") // every repo 404s
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(nil), // nothing installed
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"yt-dlp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || notes[0].Action != "fallback-pinned" || notes[0].To != YtDlpTag {
		t.Fatalf("tasks=%v notes=%v", tasks, notes)
	}
	if !strings.Contains(tasks[0].URL, YtDlpTag) {
		t.Errorf("fallback must use pinned tag URL: %s", tasks[0].URL)
	}
}

func TestUpdateLookupFailsCurrentKeepsInstalled(t *testing.T) {
	srv := mockUpstream(t, map[string]string{}, "")
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(map[rt.Kind]rt.Result{
			rt.KindYtDlp: {Kind: "yt-dlp", Found: true, Version: YtDlpTag, Source: "managed", Managed: true},
		}),
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"yt-dlp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 || notes[0].Action != "error" {
		t.Fatalf("must not downgrade/reinstall on lookup failure: tasks=%v notes=%v", tasks, notes)
	}
}

func TestUpdateChecksumMissingFailsClosed(t *testing.T) {
	// Latest exists but SHA2-256SUMS 404s: skip the tool, never install unverified.
	srv := mockUpstream(t, map[string]string{"yt-dlp/yt-dlp-nightly-builds": "2026.12.22.232701"}, "")
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(map[rt.Kind]rt.Result{
			rt.KindYtDlp: {Kind: "yt-dlp", Found: true, Version: "2026.10.10.233141", Source: "managed", Managed: true},
		}),
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"yt-dlp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 || notes[0].Action != "error" {
		t.Fatalf("tasks=%v notes=%v", tasks, notes)
	}
}

func TestUpdateDenoPerAssetChecksum(t *testing.T) {
	srv := mockUpstream(t, map[string]string{"denoland/deno": "v2.9.10"}, "")
	u := &Updater{
		APIBase: srv.URL, DownloadBase: srv.URL,
		Installed: stubInstalled(map[rt.Kind]rt.Result{
			rt.KindDeno: {Kind: "deno", Found: true, Version: "2.9.7", Source: "managed", Managed: true},
		}),
	}
	tasks, notes, err := u.UpdateTasks(context.Background(), "win32/x64", "/managed", []string{"deno"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || notes[0].Action != "update" {
		t.Fatalf("tasks=%v notes=%v", tasks, notes)
	}
	if tasks[0].SHA256 != strings.Repeat("a", 64) || !tasks[0].Zip || tasks[0].ZipInner != "deno.exe" {
		t.Errorf("deno task wrong: %+v", tasks[0])
	}
}

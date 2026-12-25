package manifest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ShahzaibRao/downpilot/backend/internal/fetch"
	"github.com/ShahzaibRao/downpilot/backend/internal/probe"
	rt "github.com/ShahzaibRao/downpilot/backend/internal/runtime"
)

// Update-to-latest resolution.
//
// The pinned manifest (assets.gen.go) is the reproducible first-install
// baseline. But yt-dlp/gallery-dl extractors break as sites change, and a
// pinned build goes stale within weeks — downloads then fail, and "update"
// must mean "fetch the newest upstream build", not "re-download the pin".
// (Observed 2026-12-25: Oct pins could no longer download, and the update
// button re-fetched nothing — present tools were skipped, and even forced
// it would have re-downloaded the same stale pins.)
//
// UpdateTasks resolves each tool's latest upstream release at update time
// so one click (or the startup background check) always lands on current
// extractors without an app release.
//
// Safety rails:
//   - Never downgrade: a tool is replaced only when latest > installed.
//   - Manual (user-specified) binaries are never touched.
//   - SHA-256 verified against upstream checksums where published
//     (yt-dlp SHA2-256SUMS, deno <asset>.sha256sum); if an expected
//     checksum cannot be fetched, that tool is skipped (fail closed).
//     gallery-dl/ffmpeg publish no checksums; those rely on HTTPS.
//   - If the upstream lookup fails (offline, rate-limited), fall back to
//     the pinned task only when the tool is missing or older than the pin.

type upstream struct {
	repo string // owner/name on GitHub
	// checksum: "" = none published; "sums" = SHA2-256SUMS in the release;
	// "per-asset" = <asset>.sha256sum next to the asset.
	checksum string
}

var upstreams = map[rt.Kind]upstream{
	rt.KindYtDlp:     {repo: "yt-dlp/yt-dlp-nightly-builds", checksum: "sums"},
	rt.KindGalleryDl: {repo: "gdl-org/builds"},
	rt.KindDeno:      {repo: "denoland/deno", checksum: "per-asset"},
	rt.KindFFmpeg:    {repo: "eugeneware/ffmpeg-static"},
	rt.KindFFprobe:   {repo: "eugeneware/ffmpeg-static"},
}

// UpdateNote explains, per tool, what update resolution decided. The CLI
// streams these to the UI so an update click always shows an outcome.
type UpdateNote struct {
	Tool    string `json:"tool"`
	Action  string `json:"action"` // update | up-to-date | skip-manual | fallback-pinned | error
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Message string `json:"message,omitempty"`
}

// Updater resolves latest upstream releases. Zero-value fields get defaults;
// tests inject a local server via APIBase/DownloadBase and stub Installed.
type Updater struct {
	APIBase      string // default https://api.github.com
	DownloadBase string // default https://github.com
	Client       *http.Client
	// Installed reports the currently detected tool (default: rt.FindOne).
	Installed func(kind rt.Kind, managedDir string) rt.Result
}

func (u *Updater) apiBase() string {
	if u.APIBase != "" {
		return strings.TrimSuffix(u.APIBase, "/")
	}
	return "https://api.github.com"
}

func (u *Updater) downloadBase() string {
	if u.DownloadBase != "" {
		return strings.TrimSuffix(u.DownloadBase, "/")
	}
	return "https://github.com"
}

func (u *Updater) client() *http.Client {
	if u.Client != nil {
		return u.Client
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (u *Updater) installed(kind rt.Kind, managedDir string) rt.Result {
	if u.Installed != nil {
		return u.Installed(kind, managedDir)
	}
	return rt.FindOne(kind, rt.Options{ManagedDir: managedDir})
}

// pinnedTag is the manifest-pinned version for a tool.
func pinnedTag(kind rt.Kind) string {
	switch kind {
	case rt.KindYtDlp:
		return YtDlpTag
	case rt.KindGalleryDl:
		return GalleryDlTag
	case rt.KindDeno:
		return DenoTag
	default:
		return FFmpegTag
	}
}

// assetFor returns the release asset for a tool/platform (same names across
// upstream versions — verified against latest releases 2026-12-25).
func assetFor(platform string, kind rt.Kind) (asset, bool) {
	switch kind {
	case rt.KindYtDlp:
		a, ok := ytdlpAssets[platform]
		return a, ok
	case rt.KindGalleryDl:
		a, ok := gallerydlAssets[platform]
		return a, ok
	case rt.KindDeno:
		a, ok := denoAssets[platform]
		return a, ok
	default: // ffmpeg / ffprobe
		byKind, ok := ffmpegAssets[platform]
		if !ok {
			return asset{}, false
		}
		a, ok := byKind[kind]
		return a, ok
	}
}

// taskFor builds the install task for a specific upstream tag.
func (u *Updater) taskFor(platform, managedDir string, kind rt.Kind, repo, tag, sha string) (fetch.Task, bool) {
	a, ok := assetFor(platform, kind)
	if !ok {
		return fetch.Task{}, false
	}
	task := fetch.Task{
		Tool:   string(kind),
		URL:    u.downloadBase() + "/" + repo + "/releases/download/" + tag + "/" + a.Name,
		SHA256: sha,
		Target: filepath.Join(managedDir, targetName(platform, kind)),
	}
	switch kind {
	case rt.KindFFmpeg, rt.KindFFprobe:
		task.URL += ".gz"
		task.Gzip = true
	case rt.KindDeno:
		task.Zip = true
		task.ZipInner = "deno"
		if platform == "win32/x64" {
			task.ZipInner = "deno.exe"
		}
	}
	return task, true
}

// latestTag asks GitHub for a repo's latest release tag.
func (u *Updater) latestTag(ctx context.Context, repo string) (string, error) {
	url := u.apiBase() + "/repos/" + repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "DownPilot/dp-deps")
	resp, err := u.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github api %s: %s", repo, resp.Status)
	}
	var body struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", err
	}
	if body.TagName == "" {
		return "", fmt.Errorf("github api %s: empty tag_name", repo)
	}
	return body.TagName, nil
}

// upstreamChecksum fetches the published SHA-256 for an asset. Tools whose
// upstream publishes none return "" (fetch then relies on HTTPS only).
func (u *Updater) upstreamChecksum(ctx context.Context, up upstream, tag, assetName string) (string, error) {
	switch up.checksum {
	case "":
		return "", nil
	case "sums":
		text, err := u.getText(ctx, u.downloadBase()+"/"+up.repo+"/releases/download/"+tag+"/SHA2-256SUMS")
		if err != nil {
			return "", err
		}
		for _, line := range strings.Split(text, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == assetName {
				return fields[0], nil
			}
		}
		return "", fmt.Errorf("checksum for %s not found in SHA2-256SUMS", assetName)
	case "per-asset":
		text, err := u.getText(ctx, u.downloadBase()+"/"+up.repo+"/releases/download/"+tag+"/"+assetName+".sha256sum")
		if err != nil {
			return "", err
		}
		fields := strings.Fields(text)
		if len(fields) == 0 || len(fields[0]) != 64 {
			return "", fmt.Errorf("malformed checksum file for %s", assetName)
		}
		return fields[0], nil
	}
	return "", fmt.Errorf("unknown checksum mode %q", up.checksum)
}

func (u *Updater) getText(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "DownPilot/dp-deps")
	resp, err := u.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(b), err
}

// UpdateTasks resolves, per requested tool, whether to install the latest
// upstream build. It returns the install tasks plus a note per tool.
func (u *Updater) UpdateTasks(ctx context.Context, platform, managedDir string, only []string) ([]fetch.Task, []UpdateNote, error) {
	want := make(map[string]bool, len(only))
	for _, k := range only {
		want[k] = true
	}
	need := func(kind rt.Kind) bool { return len(want) == 0 || want[string(kind)] }

	kinds := []rt.Kind{rt.KindYtDlp, rt.KindFFmpeg, rt.KindFFprobe, rt.KindGalleryDl, rt.KindDeno}
	tagCache := map[string]string{}
	tagErr := map[string]error{}

	var tasks []fetch.Task
	var notes []UpdateNote
	for _, kind := range kinds {
		if !need(kind) {
			continue
		}
		a, ok := assetFor(platform, kind)
		if !ok {
			// No upstream build for this platform (e.g. gallery-dl linux/arm64): skip.
			continue
		}
		up := upstreams[kind]
		inst := u.installed(kind, managedDir)
		note := UpdateNote{Tool: string(kind), From: inst.Version}

		if inst.Found && inst.Source == string(rt.SourceManual) {
			note.Action = "skip-manual"
			note.Message = "user-specified binary, left untouched"
			notes = append(notes, note)
			continue
		}

		tag, cached := tagCache[up.repo]
		if !cached {
			tag, tagErr[up.repo] = u.latestTag(ctx, up.repo)
			tagCache[up.repo] = tag
		}
		if err := tagErr[up.repo]; err != nil {
			// Lookup failed: pinned fallback only when missing or older than
			// the pin — never downgrade a newer installed build.
			if !inst.Found || probe.CompareVersions(inst.Version, pinnedTag(kind)) < 0 {
				if pinned, perr := TasksFor(platform, managedDir, []string{string(kind)}); perr == nil && len(pinned) > 0 {
					tasks = append(tasks, pinned...)
					note.Action = "fallback-pinned"
					note.To = pinnedTag(kind)
					note.Message = "latest lookup failed (" + err.Error() + "), installing pinned build"
				} else {
					note.Action = "error"
					note.Message = "latest lookup failed: " + err.Error()
				}
			} else {
				note.Action = "error"
				note.Message = "latest lookup failed, keeping installed build: " + err.Error()
			}
			notes = append(notes, note)
			continue
		}

		note.To = tag
		if inst.Found && probe.CompareVersions(inst.Version, tag) >= 0 {
			note.Action = "up-to-date"
			notes = append(notes, note)
			continue
		}

		sha, err := u.upstreamChecksum(ctx, up, tag, a.Name)
		if err != nil {
			note.Action = "error"
			note.Message = "checksum lookup failed, skipping update: " + err.Error()
			notes = append(notes, note)
			continue
		}
		task, ok := u.taskFor(platform, managedDir, kind, up.repo, tag, sha)
		if !ok {
			continue
		}
		tasks = append(tasks, task)
		note.Action = "update"
		notes = append(notes, note)
	}
	return tasks, notes, nil
}

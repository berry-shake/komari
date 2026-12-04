package frontend

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	archiveAsset      = "dist-release.zip"
	maxListBytes      = 4 << 20
	maxManifestBytes  = 1 << 20
	maxArchiveBytes   = 64 << 20
	maxExtractedBytes = 256 << 20
	maxFiles          = 20000
	// Manifests are fetched newest first, and only for a few releases.
	maxManifestFetches = 5
)

// Release is a published web release and whether this server can use it.
type Release struct {
	Version     string `json:"version"`
	RequiresAPI int    `json:"requires_api,omitempty"`
	Compatible  bool   `json:"compatible"`
	archive     string
	checksum    string
}

type CheckResult struct {
	CheckedAt time.Time `json:"checked_at"`
	// Latest is the newest release; Available is the newest compatible
	// release newer than the frontend in use, or null.
	Latest    *Release `json:"latest"`
	Available *Release `json:"available"`
	Error     string   `json:"error,omitempty"`
}

var numericVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func parseVersion(v string) []int {
	m := numericVersion.FindStringSubmatch(v)
	if m == nil {
		return nil
	}
	out := make([]int, 3)
	for i := range out {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return nil
		}
		out[i] = n
	}
	return out
}

// compareVersions orders numeric x.y.z versions; anything else sorts first.
func compareVersions(a, b string) int {
	pa, pb := parseVersion(a), parseVersion(b)
	switch {
	case pa == nil && pb == nil:
		return 0
	case pa == nil:
		return -1
	case pb == nil:
		return 1
	}
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] > pb[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

func (m *Manager) get(ctx context.Context, target, accept string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "komari-frontend-update")
	resp, err := m.opts.Client.Do(req)
	if err != nil {
		// Report the cause without Go's "Get <url>:" wrapper.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, urlErr.Err
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("响应超过 %d 字节", limit)
	}
	return body, nil
}

type candidate struct {
	Release
	manifest string
}

// findRelease lists recent releases and reports the newest one and the newest
// compatible one newer than current. Drafts, prereleases, non-numeric tags and
// releases without the archive, its checksum and a separate manifest are
// ignored.
func (m *Manager) findRelease(ctx context.Context, current string) (*CheckResult, error) {
	list := fmt.Sprintf("%s/repos/%s/releases?per_page=30", strings.TrimSuffix(m.opts.API, "/"), m.opts.Repo)
	body, err := m.get(ctx, list, "application/vnd.github+json", maxListBytes)
	if err != nil {
		return nil, fmt.Errorf("查询前端版本失败: %w", err)
	}
	var releases []struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("解析前端版本列表失败: %w", err)
	}
	var found []candidate
	for _, r := range releases {
		if r.Draft || r.Prerelease || parseVersion(r.Tag) == nil {
			continue
		}
		c := candidate{Release: Release{Version: r.Tag}}
		for _, a := range r.Assets {
			switch a.Name {
			case archiveAsset:
				c.archive = a.URL
			case archiveAsset + ".sha256":
				c.checksum = a.URL
			case ManifestFile:
				c.manifest = a.URL
			}
		}
		if c.archive != "" && c.checksum != "" && c.manifest != "" {
			found = append(found, c)
		}
	}
	sort.Slice(found, func(i, j int) bool { return compareVersions(found[i].Version, found[j].Version) > 0 })
	res := &CheckResult{CheckedAt: time.Now().UTC()}
	if len(found) > 0 && compareVersions(found[0].Version, current) <= 0 {
		res.Latest = &Release{Version: found[0].Version, Compatible: true}
		return res, nil
	}
	for i, c := range found {
		if i >= maxManifestFetches || compareVersions(c.Version, current) <= 0 {
			break
		}
		raw, err := m.get(ctx, c.manifest, "application/octet-stream", maxManifestBytes)
		if err != nil {
			return nil, fmt.Errorf("读取前端 %s 的清单失败: %w", c.Version, err)
		}
		var man Manifest
		if json.Unmarshal(raw, &man) != nil || man.Version != c.Version {
			continue
		}
		rel := c.Release
		rel.RequiresAPI = man.Required()
		rel.Compatible = rel.RequiresAPI <= m.opts.Level
		if res.Latest == nil {
			latest := rel
			res.Latest = &latest
		}
		if rel.Compatible {
			res.Available = &rel
			break
		}
	}
	return res, nil
}

// install downloads a release, checks it against the checksum published with
// it, unpacks it beside the installed releases and switches to it. The switch
// is a rename of a complete directory plus a pointer update, so a failure
// leaves the frontend in use untouched.
func (m *Manager) install(ctx context.Context, rel Release) error {
	sumRaw, err := m.get(ctx, rel.checksum, "application/octet-stream", 4096)
	if err != nil {
		return fmt.Errorf("下载校验值失败: %w", err)
	}
	fields := strings.Fields(string(sumRaw))
	if len(fields) == 0 {
		return errors.New("校验值文件为空")
	}
	want := strings.ToLower(fields[0])
	if _, err := hex.DecodeString(want); err != nil || len(want) != 64 {
		return errors.New("校验值格式无效")
	}
	data, err := m.get(ctx, rel.archive, "application/octet-stream", maxArchiveBytes)
	if err != nil {
		return fmt.Errorf("下载前端 %s 失败: %w", rel.Version, err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("前端 %s 的 SHA-256 校验失败", rel.Version)
	}
	tmp, err := os.MkdirTemp(m.opts.Dir, ".install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := extract(data, tmp); err != nil {
		return fmt.Errorf("解压前端 %s 失败: %w", rel.Version, err)
	}
	man, err := readManifest(os.DirFS(tmp))
	switch {
	case err != nil:
		return fmt.Errorf("前端 %s 缺少有效的 %s", rel.Version, ManifestFile)
	case man.Version != rel.Version:
		return fmt.Errorf("前端包版本 %q 与发布版本 %s 不一致", man.Version, rel.Version)
	case man.Required() > m.opts.Level:
		return fmt.Errorf("前端 %s 需要接口级别 %d，当前服务端为 %d", rel.Version, man.Required(), m.opts.Level)
	}
	if info, err := os.Stat(filepath.Join(tmp, filepath.FromSlash(indexFile))); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("前端 %s 缺少 %s", rel.Version, indexFile)
	}
	final := filepath.Join(m.opts.Dir, rel.Version)
	if err := os.RemoveAll(final); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(m.opts.Dir, pointerFile), rel.Version+"\n"); err != nil {
		return err
	}
	m.reload()
	if st := m.state.Load(); st.source != SourceInstalled || st.manifest.Version != rel.Version {
		return fmt.Errorf("前端 %s 未能启用", rel.Version)
	}
	m.prune(rel.Version)
	return nil
}

// extract unpacks a zip archive into dest. It rejects absolute or escaping
// paths, links and special files, duplicate entries and archives that expand
// beyond the size or file count limits, instead of skipping entries.
func extract(data []byte, dest string) error {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	if len(r.File) > maxFiles {
		return fmt.Errorf("文件数量超过 %d", maxFiles)
	}
	var total uint64
	for _, f := range r.File {
		if strings.Contains(f.Name, `\`) {
			return fmt.Errorf("不允许的路径 %q", f.Name)
		}
		name := path.Clean(f.Name)
		if !fs.ValidPath(name) || name == "." {
			return fmt.Errorf("不允许的路径 %q", f.Name)
		}
		mode := f.Mode()
		target := filepath.Join(dest, filepath.FromSlash(name))
		if mode.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("不支持的文件类型 %q", f.Name)
		}
		total += f.UncompressedSize64
		if total > maxExtractedBytes {
			return fmt.Errorf("解压后超过 %d 字节", maxExtractedBytes)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := writeEntry(f, target); err != nil {
			return err
		}
	}
	return nil
}

func writeEntry(f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("写入 %q 失败: %w", f.Name, err)
	}
	n, err := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if uint64(n) != f.UncompressedSize64 {
		return fmt.Errorf("%q 的实际大小与压缩包记录不符", f.Name)
	}
	return nil
}

func readManifest(fsys fs.FS) (Manifest, error) {
	var man Manifest
	b, err := fs.ReadFile(fsys, ManifestFile)
	if err != nil {
		return man, err
	}
	err = json.Unmarshal(b, &man)
	return man, err
}

func writeAtomic(name, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(name), ".pointer-")
	if err != nil {
		return err
	}
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), name)
}

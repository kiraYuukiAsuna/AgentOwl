package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const npmCLI = "https://registry.npmjs.org/@larksuite/cli"

type larkRelease struct {
	version, digest, source string
}

func releaseName(version string) string {
	return fmt.Sprintf("lark-cli-%s-%s-%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
}

func stableVersion(v string) bool {
	parsed, err := parseSemantic(v)
	return err == nil && strings.Join(parsed.core[:], ".") == v
}

func newerCLI(current, latest string) bool {
	if !stableVersion(latest) {
		return false
	}
	if current == "" {
		return true
	}
	a, err := parseSemantic(current)
	b, _ := parseSemantic(latest)
	return err == nil && compareSemantic(a, b) < 0
}

func validDigest(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 64 && err == nil
}

func releaseHTTP() *http.Client {
	return &http.Client{Timeout: 75 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 4 || req.URL.Scheme != "https" || req.URL.User != nil || !contains([]string{
			"github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com",
			"registry.npmjs.org", "registry.npmmirror.com", "cdn.npmmirror.com",
		}, req.URL.Host) {
			return errors.New("invalid release redirect")
		}
		return nil
	}}
}

func releaseFetch(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "AgentOwl")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return nil, errors.New("release unavailable")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, errors.New("invalid download")
	}
	return body, nil
}

// Only read the requested regular file. Never extract paths supplied by the archive.
func releaseFile(raw []byte, name string, limit int64, dst io.Writer) error {
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, limit+(4<<20)))
	for {
		h, err := tr.Next()
		if err != nil {
			return err
		}
		if strings.TrimPrefix(h.Name, "./") == name && h.Typeflag == tar.TypeReg && h.Size > 0 && h.Size <= limit {
			_, err = io.CopyN(dst, tr, h.Size)
			return err
		}
	}
}

func latestLarkRelease(ctx context.Context, client *http.Client) (larkRelease, error) {
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := releaseFetch(check, client, "https://api.github.com/repos/larksuite/cli/releases/latest", 2<<20)
	var gh struct {
		Tag               string `json:"tag_name"`
		Draft, Prerelease bool
		Assets            []struct{ Name, Digest string }
	}
	invalid := Fail(422, "lark_release", "无法验证官方发行包，请稍后重新检查更新")
	if err == nil {
		if json.Unmarshal(raw, &gh) != nil || gh.Draft || gh.Prerelease || !strings.HasPrefix(gh.Tag, "v") || !stableVersion(gh.Tag[1:]) {
			return larkRelease{}, invalid
		}
		version := gh.Tag[1:]
		for _, a := range gh.Assets {
			digest, ok := strings.CutPrefix(a.Digest, "sha256:")
			if a.Name == releaseName(version) && ok && validDigest(digest) {
				return larkRelease{version, digest, "GitHub"}, nil
			}
		}
		return larkRelease{}, invalid
	}

	// The official npm installer ships the release checksums inside its package.
	var pkg struct {
		Name, Version string
		Dist          struct{ Integrity string }
	}
	raw, err = releaseFetch(ctx, client, npmCLI+"/latest", 1<<20)
	if err != nil || json.Unmarshal(raw, &pkg) != nil || pkg.Name != "@larksuite/cli" || !stableVersion(pkg.Version) {
		return larkRelease{}, Fail(422, "lark_release", "无法访问 GitHub Release 和官方 npm 包，请检查网络后重试")
	}
	raw, err = releaseFetch(ctx, client, npmCLI+"/-/cli-"+pkg.Version+".tgz", 4<<20)
	sum := sha512.Sum512(raw)
	var checksums bytes.Buffer
	if err != nil || pkg.Dist.Integrity != "sha512-"+base64.StdEncoding.EncodeToString(sum[:]) ||
		releaseFile(raw, "package/checksums.txt", 128<<10, &checksums) != nil {
		return larkRelease{}, invalid
	}
	for line := range strings.SplitSeq(checksums.String(), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == releaseName(pkg.Version) && validDigest(f[0]) {
			return larkRelease{pkg.Version, f[0], "npm"}, nil
		}
	}
	return larkRelease{}, invalid
}

func cliProbe(ctx context.Context, path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"HOME=/tmp", "LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1", "LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1"}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func installedCLI(ctx context.Context, path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", Fail(422, "lark_cli", "无法读取 lark-cli 程序文件")
	}
	out, err := cliProbe(ctx, path, "--version")
	v, ok := strings.CutPrefix(out, "lark-cli version ")
	if err != nil || !ok || !stableVersion(v) {
		return "", Fail(422, "lark_cli", "无法确认 lark-cli 版本")
	}
	return v, nil
}

func (r larkRelease) stage(ctx context.Context, client *http.Client, dir string) (string, error) {
	if !stableVersion(r.version) || !validDigest(r.digest) {
		return "", Conflict
	}
	file := "/v" + r.version + "/" + releaseName(r.version)
	primary, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	raw, err := releaseFetch(primary, client, "https://github.com/larksuite/cli/releases/download"+file, 64<<20)
	if err != nil {
		raw, err = releaseFetch(ctx, client, "https://registry.npmmirror.com/-/binary/lark-cli"+file, 64<<20)
	}
	if err != nil {
		return "", Fail(422, "lark_download", "发行包下载失败，请检查 Worker 网络后重试")
	}
	if Hash(raw) != r.digest {
		return "", Fail(422, "lark_checksum", "发行包 SHA-256 校验失败，已停止更新")
	}
	tmp, err := os.CreateTemp(dir, ".lark-cli-*")
	if err != nil {
		return "", Fail(422, "lark_storage", "Worker 无法写入 lark-bin 目录，请检查挂载和权限")
	}
	path := tmp.Name()
	err = releaseFile(raw, "lark-cli", 128<<20, tmp)
	if closeErr := tmp.Close(); err != nil || closeErr != nil || os.Chmod(path, 0700) != nil {
		os.Remove(path)
		return "", Fail(422, "lark_unpack", "解压 lark-cli 失败，请检查发行包和磁盘空间")
	}
	return path, nil
}

func verifyCandidate(ctx context.Context, path, version string) error {
	invalid := Fail(422, "lark_compatibility", "新版本未通过版本或采集命令检查，已保留原版本")
	if got, err := installedCLI(ctx, path); err != nil || got != version {
		return invalid
	}
	for _, args := range [][]string{
		{"auth", "login", "--no-wait", "--device-code"},
		{"im", "+chat-messages-list", "--as", "--page-token", "--no-reactions"},
		{"im", "+threads-messages-list", "--as", "--page-token", "--no-reactions"},
	} {
		out, err := cliProbe(ctx, path, args[0], args[1], "--help")
		for _, flag := range args[2:] {
			if err != nil || !strings.Contains(out, flag) {
				return invalid
			}
		}
	}
	return nil
}

func (s *Service) cliPath() string {
	return filepath.Join(s.Config.DataDir, "lark-bin", "lark-cli")
}

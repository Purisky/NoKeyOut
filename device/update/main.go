// nokeyout-update — signed release client for NoKeyOut.
//
// It never installs code by itself: nk-deploy does the backup/switch/smoke/
// rollback. This tool verifies a signed manifest, stages the matching asset,
// and starts nk-deploy in its own systemd cgroup so a panel restart cannot
// kill the updater mid-flight.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultManifest  = "https://nokeyout.com/releases/stable/manifest.json"
	defaultPubKey    = "/etc/nokeyout/release.pub"
	defaultVersion   = "/var/lib/nokeyout/VERSION"
	defaultBackup    = "/var/lib/nokeyout/last-good-nk"
	defaultMagpie    = "/var/lib/nokeyout/last-good-version"
	defaultUpdateDir = "/var/lib/nokeyout/update"
	defaultUpgrade   = "/usr/local/bin/nokeyout-upgrade"
	defaultEnvFile   = "/etc/nokeyout/update.env"
	manifestLimit    = 1 << 20
	sigLimit         = 4096
	assetLimit       = 512 << 20
	defaultAttempts  = 5
	stallTimeout     = 90 * time.Second
)

type asset struct {
	URL     string   `json:"url"`
	Mirrors []string `json:"mirrors,omitempty"`
	SHA256  string   `json:"sha256"`
	Size    int64    `json:"size"`
}

type manifest struct {
	Schema     int              `json:"schema"`
	Version    string           `json:"version"`
	Channel    string           `json:"channel"`
	MinVersion string           `json:"minVersion"`
	Magpie     string           `json:"magpie"`
	Notes      string           `json:"notes"`
	Assets     map[string]asset `json:"assets"`
}

type config struct {
	manifestURL   string
	pubKey        string
	versionFile   string
	backupFile    string
	magpieFile    string
	updateDir     string
	stateFile     string
	upgrade       string
	proxy         string
	mirrors       []string
	attempts      int
	retry         time.Duration
	magpieTimeout time.Duration
	allowHTTP     bool
}

type updateState struct {
	State       string  `json:"state"`
	Version     string  `json:"version,omitempty"`
	Unit        string  `json:"unit,omitempty"`
	Message     string  `json:"message,omitempty"`
	Error       string  `json:"error,omitempty"`
	Started     string  `json:"started,omitempty"`
	Finished    string  `json:"finished,omitempty"`
	Total       int64   `json:"total,omitempty"`
	Downloaded  int64   `json:"downloaded,omitempty"`
	Percent     float64 `json:"percent,omitempty"`
	BytesPerSec int64   `json:"bytes_per_sec,omitempty"`
	Magpie      string  `json:"magpie,omitempty"`
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// readEnvFile parses a KEY=VALUE file (comments, quotes and a leading
// `export` are tolerated). The panel calls nokeyout-update through sudo, which
// resets the environment, so a file is the only way to give the updater a
// proxy or mirror list without touching the sudoers env_keep list.
func readEnvFile(path string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		out[k] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

// splitList accepts comma or whitespace separated values.
func splitList(s string) []string {
	f := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	var out []string
	for _, v := range f {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func loadConfig() config {
	fileCfg := readEnvFile(env("NOKEYOUT_UPDATE_ENV", defaultEnvFile))
	get := func(k, def string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		if v := strings.TrimSpace(fileCfg[k]); v != "" {
			return v
		}
		return def
	}
	updDir := get("NOKEYOUT_UPDATE_DIR", defaultUpdateDir)
	stateFile := get("NOKEYOUT_UPDATE_STATE", "")
	if stateFile == "" {
		stateFile = filepath.Join(updDir, "state.json")
	}
	attempts := defaultAttempts
	if n, err := strconv.Atoi(get("NOKEYOUT_UPDATE_ATTEMPTS", "")); err == nil && n > 0 {
		attempts = n
	}
	retry := 2 * time.Second
	if n, err := strconv.Atoi(get("NOKEYOUT_UPDATE_RETRY_SECONDS", "")); err == nil && n >= 0 {
		retry = time.Duration(n) * time.Second
	}
	magpieTimeout := 20 * time.Minute
	if n, err := strconv.Atoi(get("NOKEYOUT_MAGPIE_TIMEOUT_SECONDS", "")); err == nil && n > 0 {
		magpieTimeout = time.Duration(n) * time.Second
	}
	return config{
		manifestURL:   get("NOKEYOUT_RELEASE_URL", defaultManifest),
		pubKey:        get("NOKEYOUT_RELEASE_PUBKEY", defaultPubKey),
		versionFile:   get("NOKEYOUT_VERSION_FILE", defaultVersion),
		backupFile:    get("NOKEYOUT_BACKUP_FILE", defaultBackup),
		magpieFile:    get("NOKEYOUT_MAGPIE_VERSION_FILE", defaultMagpie),
		updateDir:     updDir,
		stateFile:     stateFile,
		upgrade:       get("NOKEYOUT_UPGRADE_BIN", defaultUpgrade),
		proxy:         get("NOKEYOUT_UPDATE_PROXY", ""),
		mirrors:       splitList(get("NOKEYOUT_UPDATE_MIRRORS", "")),
		attempts:      attempts,
		retry:         retry,
		magpieTimeout: magpieTimeout,
		allowHTTP:     get("NOKEYOUT_ALLOW_HTTP", "") == "1",
	}
}

type semver struct{ major, minor, patch int }

func parseSemver(s string) (semver, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, fmt.Errorf("版本号格式不是 x.y.z: %q", s)
	}
	var v semver
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return semver{}, fmt.Errorf("版本号格式不是 x.y.z: %q", s)
		}
		switch i {
		case 0:
			v.major = n
		case 1:
			v.minor = n
		case 2:
			v.patch = n
		}
	}
	return v, nil
}

func (v semver) less(o semver) bool {
	if v.major != o.major {
		return v.major < o.major
	}
	if v.minor != o.minor {
		return v.minor < o.minor
	}
	return v.patch < o.patch
}

func (v semver) String() string { return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch) }

// semverRe pulls x.y.z out of tool output such as `magpie v0.1.4678` or a unit
// file name such as /usr/local/bin/magpie-0.1.4678.
var semverRe = regexp.MustCompile(`\d+\.\d+\.\d+`)

// magpieWant returns the magpie version the manifest asks for, or "" when the
// device is already at least that new (or the manifest says nothing usable).
func magpieWant(m manifest, current string) string {
	want := strings.TrimPrefix(strings.TrimSpace(m.Magpie), "v")
	w, err := parseSemver(want)
	if err != nil {
		return ""
	}
	if strings.TrimSpace(current) == "" {
		return w.String()
	}
	c, err := parseSemver(current)
	if err != nil {
		return w.String()
	}
	if !c.less(w) {
		return ""
	}
	return w.String()
}

// magpieProbes are the fallbacks used when no lock file exists; tests clear it
// so a developer box that happens to have magpie installed stays deterministic.
var magpieProbes = [][]string{
	{"/usr/local/bin/magpie", "--version"},
	{"docker", "exec", "magpie", "magpie", "--version"},
}

// detectMagpieVersion reports the magpie build the device runs. The lock file
// written by update-magpie*.sh wins; the installed binary covers boxes whose
// magpie came straight from the release tarball and never went through it.
func detectMagpieVersion(cfg config) string {
	if v := semverRe.FindString(readTrim(cfg.magpieFile)); v != "" {
		return v
	}
	for _, probe := range magpieProbes {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := exec.CommandContext(ctx, probe[0], probe[1:]...).Output()
		cancel()
		if err != nil {
			continue
		}
		if v := semverRe.FindString(string(out)); v != "" {
			return v
		}
	}
	return ""
}

// upgradeMagpie moves magpie to the version the signed manifest pins. It runs
// after a successful NoKeyOut deploy: the wrapper (update-magpie.sh or
// update-magpie-binary.sh) does its own pull, switch, smoke test and rollback,
// so a failure here leaves the box on the previous magpie build.
func upgradeMagpie(cfg config, want string) error {
	if want == "" {
		return nil
	}
	timeout := cfg.magpieTimeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	fmt.Fprintf(os.Stderr, "升级 magpie → %s（最长 %s）\n", want, timeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cfg.upgrade, "upgrade", want)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if strings.TrimSpace(cfg.proxy) != "" {
		// magpie 要拉镜像/二进制，而 root 的 systemd-run unit 里没有代理环境变量；
		// 不传下去就会像直连 GitHub 一样吊死在 ghcr.io 上。
		for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
			cmd.Env = append(cmd.Env, k+"="+cfg.proxy)
		}
		for _, k := range []string{"NO_PROXY", "no_proxy"} {
			cmd.Env = append(cmd.Env, k+"=127.0.0.1,localhost,::1")
		}
	}
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("magpie 升级超过 %s 未完成，已中止（旧版仍在运行）", timeout)
	}
	return err
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func checkURL(raw string, allowHTTP bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("URL 非法: %q", raw)
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return nil, fmt.Errorf("只允许 https（测试可设 NOKEYOUT_ALLOW_HTTP=1）: %s", raw)
	}
	return u, nil
}

// proxyFunc prefers the explicitly configured proxy (NOKEYOUT_UPDATE_PROXY or
// update.env) and falls back to the usual HTTP(S)_PROXY/NO_PROXY variables.
// Only http/https proxies are supported: Go's net/http cannot speak SOCKS, so a
// Clash/mihomo device should point this at its mixed port, e.g.
// http://127.0.0.1:10808.
func proxyFunc(cfg config) func(*http.Request) (*url.URL, error) {
	raw := strings.TrimSpace(cfg.proxy)
	if raw == "" {
		return http.ProxyFromEnvironment
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		fmt.Fprintf(os.Stderr, "更新代理地址非法，已忽略: %q\n", cfg.proxy)
		return http.ProxyFromEnvironment
	}
	switch u.Scheme {
	case "http", "https":
		return http.ProxyURL(u)
	case "socks5", "socks5h":
		fmt.Fprintf(os.Stderr, "更新代理不支持 socks5，请填 mixed 端口（http://%s）\n", u.Host)
		return nil
	default:
		fmt.Fprintf(os.Stderr, "更新代理协议不支持: %q，已忽略\n", u.Scheme)
		return http.ProxyFromEnvironment
	}
}

func newHTTPClient(cfg config, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 proxyFunc(cfg),
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			ExpectContinueTimeout: 2 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向过多")
			}
			_, err := checkURL(req.URL.String(), cfg.allowHTTP)
			return err
		},
	}
}

func httpGet(cfg config, raw string, limit int64) ([]byte, error) {
	if _, err := checkURL(raw, cfg.allowHTTP); err != nil {
		return nil, err
	}
	client := newHTTPClient(cfg, 30*time.Second)
	resp, err := client.Get(raw)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", raw, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("响应超过 %d 字节", limit)
	}
	return b, nil
}

// loadPublicKeys accepts either one PEM file or a directory of *.pub files.
// A device can therefore trust the official key plus a fork/self-built key
// without patching the updater.
func loadPublicKeys(path string) ([]ed25519.PublicKey, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读发布公钥失败: %w", err)
	}
	files := []string{path}
	if st.IsDir() {
		files, err = filepath.Glob(filepath.Join(path, "*.pub"))
		if err != nil || len(files) == 0 {
			return nil, fmt.Errorf("目录 %s 没有 *.pub", path)
		}
	}
	var keys []ed25519.PublicKey
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("读发布公钥 %s: %w", f, err)
		}
		block, _ := pem.Decode(b)
		if block == nil {
			return nil, fmt.Errorf("发布公钥 %s 不是 PEM", f)
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("发布公钥 %s 解析失败: %w", f, err)
		}
		pub, ok := key.(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("发布公钥 %s 不是 Ed25519", f)
		}
		keys = append(keys, pub)
	}
	return keys, nil
}

func fetchManifest(cfg config) (manifest, []byte, error) {
	raw, err := httpGet(cfg, cfg.manifestURL, manifestLimit)
	if err != nil {
		return manifest{}, nil, err
	}
	sigURL, err := url.Parse(cfg.manifestURL)
	if err != nil {
		return manifest{}, nil, err
	}
	sigURL.Path += ".sig"
	sig, err := httpGet(cfg, sigURL.String(), sigLimit)
	if err != nil {
		return manifest{}, nil, fmt.Errorf("下载签名失败: %w", err)
	}
	keys, err := loadPublicKeys(cfg.pubKey)
	if err != nil {
		return manifest{}, nil, err
	}
	verified := false
	if len(sig) == ed25519.SignatureSize {
		for _, pub := range keys {
			if ed25519.Verify(pub, raw, sig) {
				verified = true
				break
			}
		}
	}
	if !verified {
		return manifest{}, nil, errors.New("manifest 签名校验失败")
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return manifest{}, nil, fmt.Errorf("manifest JSON 解析失败: %w", err)
	}
	if err := validateManifest(m); err != nil {
		return manifest{}, nil, err
	}
	return m, raw, nil
}

func validateManifest(m manifest) error {
	if m.Schema != 1 {
		return fmt.Errorf("不支持的 manifest schema: %d", m.Schema)
	}
	if _, err := parseSemver(m.Version); err != nil {
		return err
	}
	if m.MinVersion != "" {
		if _, err := parseSemver(m.MinVersion); err != nil {
			return fmt.Errorf("minVersion: %w", err)
		}
	}
	if strings.TrimSpace(m.Magpie) != "" {
		if _, err := parseSemver(m.Magpie); err != nil {
			return fmt.Errorf("magpie: %w", err)
		}
	}
	if len(m.Assets) == 0 {
		return errors.New("manifest 没有 assets")
	}
	for name, a := range m.Assets {
		if _, err := url.Parse(a.URL); err != nil || a.URL == "" {
			return fmt.Errorf("asset %s URL 非法", name)
		}
		if len(a.SHA256) != 64 {
			return fmt.Errorf("asset %s sha256 长度不对", name)
		}
		if _, err := hex.DecodeString(a.SHA256); err != nil {
			return fmt.Errorf("asset %s sha256 非法", name)
		}
		if a.Size < 0 {
			return fmt.Errorf("asset %s size 非法", name)
		}
		for _, mu := range a.Mirrors {
			if u, err := url.Parse(mu); err != nil || mu == "" || u.Host == "" {
				return fmt.Errorf("asset %s mirror URL 非法: %q", name, mu)
			}
		}
	}
	return nil
}

func currentVersion(cfg config) (semver, error) {
	s := readTrim(cfg.versionFile)
	if s == "" {
		return semver{}, fmt.Errorf("读不到当前版本 %s", cfg.versionFile)
	}
	return parseSemver(s)
}

func pickAsset(m manifest, goarch string) (string, asset, error) {
	name := "linux-" + goarch
	a, ok := m.Assets[name]
	if !ok {
		return "", asset{}, fmt.Errorf("manifest 没有 %s 的发布物", name)
	}
	return name, a, nil
}

type checkResult struct {
	OK      bool   `json:"ok"`
	Current string `json:"current"`
	Latest  string `json:"latest"`
	Channel string `json:"channel"`
	Notes   string `json:"notes,omitempty"`
	Magpie  string `json:"magpie,omitempty"`
	Asset   string `json:"asset,omitempty"`
	Error   string `json:"error,omitempty"`
}

func check(cfg config) (checkResult, manifest, error) {
	m, _, err := fetchManifest(cfg)
	if err != nil {
		return checkResult{OK: false, Error: err.Error()}, manifest{}, err
	}
	cur, err := currentVersion(cfg)
	if err != nil {
		return checkResult{OK: false, Latest: m.Version, Error: err.Error()}, m, err
	}
	latest, _ := parseSemver(m.Version)
	if m.MinVersion != "" {
		min, _ := parseSemver(m.MinVersion)
		if cur.less(min) {
			err := fmt.Errorf("当前 %s 低于最低可升级版本 %s", cur, min)
			return checkResult{OK: false, Current: cur.String(), Latest: m.Version, Error: err.Error()}, m, err
		}
	}
	name, _, err := pickAsset(m, runtime.GOARCH)
	if err != nil {
		return checkResult{OK: false, Current: cur.String(), Latest: m.Version, Error: err.Error()}, m, err
	}
	res := checkResult{OK: true, Current: cur.String(), Latest: m.Version, Channel: m.Channel, Notes: m.Notes, Magpie: m.Magpie, Asset: name}
	if !cur.less(latest) {
		if want := magpieWant(m, detectMagpieVersion(cfg)); want != "" {
			res.Notes = fmt.Sprintf("NoKeyOut 已最新，magpie 可升级到 %s", want)
			return res, m, nil
		}
		res.Notes = "已是最新版本"
	}
	return res, m, nil
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func cmdCheck(cfg config) int {
	res, _, err := check(cfg)
	printJSON(res)
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		return 1
	}
	return 0
}

func writeState(cfg config, st updateState) error {
	if err := os.MkdirAll(filepath.Dir(cfg.stateFile), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := cfg.stateFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, cfg.stateFile)
}

func readState(cfg config) updateState {
	var st updateState
	if b, err := os.ReadFile(cfg.stateFile); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func cmdStatus(cfg config) int {
	printJSON(map[string]any{
		"current":          readTrim(cfg.versionFile),
		"last_backup":      readTrim(cfg.backupFile),
		"magpie_last_good": readTrim(cfg.magpieFile),
		"state":            readState(cfg),
	})
	return 0
}

func isRoot() bool { return os.Geteuid() == 0 }

func safeTarName(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	name := filepath.Base(u.Path)
	if !strings.HasPrefix(name, "nokeyout-") || !strings.HasSuffix(name, ".tar.gz") {
		return "", fmt.Errorf("发布物文件名不合法: %q", name)
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			continue
		}
		return "", fmt.Errorf("发布物文件名含非法字符: %q", name)
	}
	return name, nil
}

// permanentError marks a failure worth skipping to the next candidate instead
// of hammering the same URL again (bad HTTP status, malformed request).
type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// candidateURLs builds the download order: the asset URL from the signed
// manifest first, then any signed mirrors, then prefixes from update.env
// (e.g. https://ghfast.top/ → https://ghfast.top/https://github.com/...).
func candidateURLs(cfg config, a asset, first string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		out = append(out, u)
	}
	add(first)
	for _, m := range a.Mirrors {
		add(m)
	}
	for _, p := range cfg.mirrors {
		add(strings.TrimRight(p, "/") + "/" + a.URL)
	}
	return out
}

type downloader struct {
	cfg     config
	version string
	started string
	total   int64
	client  *http.Client
}

func newDownloader(cfg config, version, started string, total int64) *downloader {
	return &downloader{cfg: cfg, version: version, started: started, total: total, client: newHTTPClient(cfg, 0)}
}

func (d *downloader) pct(done int64) float64 {
	if d.total <= 0 {
		return 0
	}
	p := float64(done) * 100 / float64(d.total)
	if p > 100 {
		p = 100
	}
	return p
}

// toFile downloads candidate into tmp, resuming from whatever is already there.
// A slow or flaky link therefore loses at most the current segment instead of
// restarting the whole asset: the previous code restarted from byte 0 every
// attempt and deleted the partial file on error, which made any reset fatal.
func (d *downloader) toFile(candidate, tmp string) (int64, error) {
	attempts := d.cfg.attempts
	if attempts <= 0 {
		attempts = defaultAttempts
	}
	delay := d.cfg.retry
	if delay <= 0 {
		delay = 2 * time.Second
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		n, err := d.once(candidate, tmp, attempt)
		if err == nil {
			return n, nil
		}
		lastErr = err
		if isPermanent(err) {
			return n, err
		}
		if attempt == attempts {
			break
		}
		_ = writeState(d.cfg, updateState{State: "downloading", Version: d.version, Total: d.total,
			Downloaded: n, Percent: d.pct(n), Started: d.started,
			Message: fmt.Sprintf("下载中断，%s 后从 %.1f MB 续传", delay, float64(n)/1e6)})
		fmt.Fprintf(os.Stderr, "下载中断（%s 第 %d/%d 次）：%v；%s 后续传\n", hostOf(candidate), attempt, attempts, err, delay)
		time.Sleep(delay)
		if delay < 20*time.Second {
			delay *= 2
		}
	}
	return 0, lastErr
}

func (d *downloader) once(candidate, tmp string, attempt int) (int64, error) {
	have := int64(0)
	if st, err := os.Stat(tmp); err == nil {
		have = st.Size()
	}
	if have > 0 && ((d.total > 0 && have > d.total) || have > assetLimit) {
		if err := os.Remove(tmp); err != nil {
			return 0, err
		}
		have = 0
	}
	req, err := http.NewRequest(http.MethodGet, candidate, nil)
	if err != nil {
		return 0, permanentError{fmt.Errorf("下载请求非法 %s: %w", candidate, err)}
	}
	if have > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return have, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		// 服务端接受续传
	case http.StatusOK:
		if have > 0 { // 服务端忽略 Range：从头写，否则会重复拼接
			have = 0
		}
	case http.StatusRequestedRangeNotSatisfiable:
		if d.total > 0 && have == d.total {
			return have, nil
		}
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("%s: HTTP 416（断点与远端不一致，已丢弃重下）", hostOf(candidate))
	default:
		httpErr := fmt.Errorf("%s: HTTP %d", hostOf(candidate), resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 &&
			resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return have, permanentError{httpErr}
		}
		return have, httpErr
	}
	if d.total <= 0 && resp.ContentLength > 0 {
		d.total = have + resp.ContentLength
	}

	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if have > 0 {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(tmp, flags, 0o600)
	if err != nil {
		return 0, err
	}
	pw := &downloadProgress{cfg: d.cfg, f: f, version: d.version, started: d.started,
		total: d.total, done: have, lastDone: have, attempt: attempt, source: hostOf(candidate),
		lastWrite: time.Now(), lastAt: time.Now()}
	body := newStallReader(resp.Body, stallTimeout)
	n, copyErr := io.Copy(pw, io.LimitReader(body, assetLimit+1))
	closeErr := f.Close()
	_ = body.Close() // 停掉停滞定时器（resp.Body 也会被关）
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return have + n, copyErr
	}
	return have + n, nil
}

// stallReader aborts a transfer that stops delivering bytes. A GFW-throttled or
// half-dead connection otherwise looks like a very slow download forever.
type stallReader struct {
	r       io.ReadCloser
	d       time.Duration
	t       *time.Timer
	mu      sync.Mutex
	stalled bool
}

func newStallReader(r io.ReadCloser, d time.Duration) *stallReader {
	s := &stallReader{r: r, d: d}
	s.t = time.AfterFunc(d, func() {
		s.mu.Lock()
		s.stalled = true
		s.mu.Unlock()
		_ = s.r.Close()
	})
	return s
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.t.Reset(s.d)
	}
	s.mu.Lock()
	stalled := s.stalled
	s.mu.Unlock()
	if stalled {
		return n, fmt.Errorf("下载停滞超过 %s，放弃本次传输", s.d)
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.t.Stop()
	return s.r.Close()
}

func verifyAssetFile(path string, a asset) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, assetLimit+1))
	if err != nil {
		return err
	}
	if n > assetLimit {
		return fmt.Errorf("发布物超过 %d 字节", assetLimit)
	}
	if a.Size > 0 && n != a.Size {
		return fmt.Errorf("发布物大小不符: got %d want %d", n, a.Size)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, a.SHA256) {
		return fmt.Errorf("发布物 sha256 不符: got %s want %s", got, a.SHA256)
	}
	return nil
}

func downloadAsset(cfg config, a asset, rawURL, version, started string) (string, error) {
	if _, err := checkURL(rawURL, cfg.allowHTTP); err != nil {
		return "", err
	}
	name, err := safeTarName(rawURL)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(cfg.updateDir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(cfg.updateDir, name)
	tmp := dst + ".tmp"

	candidates := candidateURLs(cfg, a, rawURL)
	var lastErr error
	for i, cand := range candidates {
		if _, err := checkURL(cand, cfg.allowHTTP); err != nil {
			lastErr = err
			continue
		}
		if i > 0 {
			fmt.Fprintf(os.Stderr, "改用下载源 %s\n", hostOf(cand))
			_ = writeState(cfg, updateState{State: "downloading", Version: version, Total: a.Size,
				Started: started, Message: "换源 " + hostOf(cand)})
		}
		d := newDownloader(cfg, version, started, a.Size)
		n, err := d.toFile(cand, tmp)
		if err != nil {
			lastErr = err
			continue
		}
		_ = writeState(cfg, updateState{State: "verifying", Version: version, Total: a.Size, Downloaded: n,
			Percent: 100, Started: started, Message: "校验发布物"})
		if err := verifyAssetFile(tmp, a); err != nil {
			_ = os.Remove(tmp)
			lastErr = err
			fmt.Fprintf(os.Stderr, "%s 校验失败：%v\n", hostOf(cand), err)
			continue
		}
		if err := os.Chmod(tmp, 0o600); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, dst); err != nil {
			return "", err
		}
		return dst, nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载源")
	}
	return "", lastErr
}

// downloadProgress writes download progress into the shared state file, at most
// four times per second. The update API polls that file while the install
// subprocess is still downloading, so the panel can show bytes and speed.
type downloadProgress struct {
	cfg       config
	f         *os.File
	version   string
	started   string
	total     int64
	done      int64
	lastDone  int64
	attempt   int
	source    string
	lastWrite time.Time
	lastAt    time.Time
}

func (d *downloadProgress) Write(p []byte) (int, error) {
	n, err := d.f.Write(p)
	if n > 0 {
		d.done += int64(n)
		now := time.Now()
		if now.Sub(d.lastWrite) >= 250*time.Millisecond || (d.total > 0 && d.done >= d.total) {
			bps := int64(0)
			if secs := now.Sub(d.lastAt).Seconds(); secs > 0 {
				bps = int64(float64(d.done-d.lastDone) / secs)
			}
			pct := 0.0
			if d.total > 0 {
				pct = float64(d.done) * 100 / float64(d.total)
				if pct > 100 {
					pct = 100
				}
			}
			msg := fmt.Sprintf("下载 %.1f MB", float64(d.done)/1e6)
			if d.total > 0 {
				msg = fmt.Sprintf("下载 %.1f/%.1f MB", float64(d.done)/1e6, float64(d.total)/1e6)
			}
			if d.source != "" {
				msg += " · " + d.source
			}
			if d.attempt > 1 {
				msg += fmt.Sprintf(" · 第 %d 次", d.attempt)
			}
			_ = writeState(d.cfg, updateState{State: "downloading", Version: d.version, Total: d.total,
				Downloaded: d.done, Percent: pct, BytesPerSec: bps, Started: d.started, Message: msg})
			d.lastWrite, d.lastDone, d.lastAt = now, d.done, now
		}
	}
	return n, err
}

// deployEnv marks nk-deploy as called by an updater that upgrades magpie
// itself after the deploy. The wrapper skips its own magpie sync then, so a
// 96 MB gateway pull is not attempted twice; an updater too old to set this
// leaves the wrapper to do it.
func deployEnv() []string {
	return append(os.Environ(), "NK_MAGPIE_HANDLED=1")
}

func newUnit() string {
	return fmt.Sprintf("nokeyout-update-%s-%d", time.Now().Format("20060102150405"), os.Getpid())
}

func startUnit(cfg config, unit, command string, args ...string) error {
	cmdArgs := []string{
		"--unit=" + unit,
		"--collect",
		"--property=Type=oneshot",
		"--property=TimeoutStartSec=3600",
		"--description=NoKeyOut self-update",
		"--setenv=NOKEYOUT_SCREEN=" + os.Getenv("NOKEYOUT_SCREEN"),
		"--setenv=NOKEYOUT_UPDATE_DIR=" + cfg.updateDir,
		"--setenv=NOKEYOUT_UPDATE_STATE=" + cfg.stateFile,
		"--setenv=NOKEYOUT_UPGRADE_BIN=" + cfg.upgrade,
		"--setenv=NOKEYOUT_VERSION_FILE=" + cfg.versionFile,
		command,
	}
	cmdArgs = append(cmdArgs, args...)
	out, err := exec.Command("systemd-run", cmdArgs...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run 失败: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		return "/usr/local/bin/nokeyout-update"
	}
	return p
}

func cmdRunDeploy(cfg config, args []string) int {
	if !isRoot() {
		fmt.Fprintln(os.Stderr, "run-deploy 需要 root")
		return 1
	}
	if len(args) < 3 {
		fmt.Fprintln(os.Stderr, "内部命令: run-deploy <tar> <version> <unit> [magpie]")
		return 2
	}
	tarPath, version, unit := args[0], args[1], args[2]
	magpieVer := ""
	if len(args) > 3 {
		magpieVer = args[3]
	}
	prev := readState(cfg)
	started := prev.Started
	if started == "" {
		started = time.Now().Format(time.RFC3339)
	}
	writeState(cfg, updateState{State: "running", Version: version, Unit: unit, Total: prev.Total,
		Downloaded: prev.Downloaded, Percent: 100, Started: started, Message: "安装中"})
	cmd := exec.Command(cfg.upgrade, "nk-deploy", tarPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = deployEnv()
	err := cmd.Run()
	st := updateState{State: "success", Version: version, Unit: unit, Total: prev.Total,
		Downloaded: prev.Downloaded, Percent: 100, Started: started,
		Finished: time.Now().Format(time.RFC3339), Message: "已部署"}
	if err != nil {
		st.State = "failed"
		st.Error = err.Error()
		writeState(cfg, st)
		return exitCode(err)
	}
	// NoKeyOut 装好了再拉 magpie：manifest 里的 magpie 就是这一版搭配的网关版本。
	st.Message = deployMsg(cfg, version, magpieVer, &st)
	writeState(cfg, st)
	return 0
}

// deployMsg fills st.Magpie and returns the user-visible summary, upgrading
// magpie in place when the manifest pins a newer build. A magpie failure is
// reported but does not mark the (finished) NoKeyOut deploy as failed.
func deployMsg(cfg config, version, magpieVer string, st *updateState) string {
	cur := detectMagpieVersion(cfg)
	want := magpieWant(manifest{Magpie: magpieVer}, cur)
	if want == "" {
		if cur == "" {
			return fmt.Sprintf("已部署 %s", version)
		}
		return fmt.Sprintf("已部署 %s · magpie %s", version, cur)
	}
	st.Magpie = want
	if st.State == "success" {
		_ = writeState(cfg, updateState{State: "running", Version: version, Unit: st.Unit, Magpie: want,
			Total: st.Total, Downloaded: st.Downloaded, Percent: 100, Started: st.Started,
			Message: fmt.Sprintf("magpie %s → %s", orDash(cur), want)})
	}
	if err := upgradeMagpie(cfg, want); err != nil {
		fmt.Fprintln(os.Stderr, "magpie 升级失败:", err)
		st.Magpie = cur
		st.Error = fmt.Sprintf("magpie 升级失败：%v（NoKeyOut %s 已部署，magpie 仍为 %s）", err, version, orDash(cur))
		return fmt.Sprintf("已部署 %s · magpie 仍是 %s", version, orDash(cur))
	}
	if got := detectMagpieVersion(cfg); got != "" {
		st.Magpie = got
		return fmt.Sprintf("已部署 %s · magpie %s", version, got)
	}
	return fmt.Sprintf("已部署 %s · magpie %s", version, want)
}

func orDash(s string) string {
	if s == "" {
		return "未知"
	}
	return s
}

func cmdRunRollback(cfg config, args []string) int {
	if !isRoot() {
		fmt.Fprintln(os.Stderr, "run-rollback 需要 root")
		return 1
	}
	unit := ""
	if len(args) > 0 {
		unit = args[0]
	}
	prev := readState(cfg)
	started := prev.Started
	if started == "" {
		started = time.Now().Format(time.RFC3339)
	}
	writeState(cfg, updateState{State: "rolling_back", Unit: unit, Started: started, Message: "回滚中"})
	cmd := exec.Command(cfg.upgrade, "nk-rollback")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	st := updateState{State: "rolled_back", Unit: unit, Started: started,
		Finished: time.Now().Format(time.RFC3339), Message: "已回滚"}
	if err != nil {
		st.State = "failed"
		st.Error = err.Error()
	}
	writeState(cfg, st)
	return exitCode(err)
}

func cmdInstall(cfg config, args []string, foreground bool) int {
	if !isRoot() {
		fmt.Fprintln(os.Stderr, "install 需要 root")
		return 1
	}
	res, m, err := check(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		return 1
	}
	cur, _ := parseSemver(res.Current)
	latest, _ := parseSemver(m.Version)
	magpieWantVer := magpieWant(m, detectMagpieVersion(cfg))
	if !cur.less(latest) {
		// NoKeyOut 已最新，但 manifest 指定了更新的 magpie：面板的「更新」按钮
		// 仍要把网关拉上去，否则网关会永远靠人手单拎（0.4.x 的老毛病）。
		if magpieWantVer != "" {
			return magpieOnly(cfg, magpieWantVer)
		}
		fmt.Fprintf(os.Stderr, "已是最新版本 %s\n", cur)
		return 0
	}
	if len(args) > 0 && args[0] != "" && args[0] != m.Version {
		fmt.Fprintf(os.Stderr, "manifest 最新版本是 %s，不是 %s\n", m.Version, args[0])
		return 1
	}
	name, a, err := pickAsset(m, runtime.GOARCH)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	started := time.Now().Format(time.RFC3339)
	total := a.Size
	writeState(cfg, updateState{State: "downloading", Version: m.Version, Total: total,
		Started: started, Message: "下载发布物"})
	fmt.Fprintf(os.Stderr, "下载 %s %s\n", name, m.Version)
	tarPath, err := downloadAsset(cfg, a, a.URL, m.Version, started)
	if err != nil {
		st := readState(cfg)
		st.State = "failed"
		st.Version = m.Version
		st.Started = started
		st.Finished = time.Now().Format(time.RFC3339)
		st.Error = err.Error()
		writeState(cfg, st)
		fmt.Fprintln(os.Stderr, "下载失败:", err)
		return 1
	}
	if foreground {
		writeState(cfg, updateState{State: "running", Version: m.Version, Total: total,
			Downloaded: total, Percent: 100, Started: started, Message: "nk-deploy running"})
		cmd := exec.Command(cfg.upgrade, "nk-deploy", tarPath)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Env = deployEnv()
		if err := cmd.Run(); err != nil {
			writeState(cfg, updateState{State: "failed", Version: m.Version, Total: total,
				Downloaded: total, Percent: 100, Started: started, Finished: time.Now().Format(time.RFC3339), Error: err.Error()})
			fmt.Fprintln(os.Stderr, "部署失败:", err)
			return 1
		}
		st := updateState{State: "success", Version: m.Version, Total: total,
			Downloaded: total, Percent: 100, Started: started, Finished: time.Now().Format(time.RFC3339), Message: "deployed"}
		st.Message = deployMsg(cfg, m.Version, m.Magpie, &st)
		writeState(cfg, st)
		fmt.Println("deployed", m.Version, "·", st.Message)
		return 0
	}
	unit := newUnit()
	if err := writeState(cfg, updateState{State: "starting", Version: m.Version, Unit: unit, Total: total,
		Downloaded: total, Percent: 100, Started: started, Message: "准备部署"}); err != nil {
		fmt.Fprintln(os.Stderr, "写状态失败:", err)
		return 1
	}
	if err := startUnit(cfg, unit, selfPath(), "run-deploy", tarPath, m.Version, unit, m.Magpie); err != nil {
		writeState(cfg, updateState{State: "failed", Version: m.Version, Unit: unit, Total: total,
			Downloaded: total, Percent: 100, Started: started, Finished: time.Now().Format(time.RFC3339), Error: err.Error()})
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("update started: %s\n", unit)
	return 0
}

// magpieOnly upgrades magpie when NoKeyOut itself is already current, so the
// panel's update button still brings the gateway up to the manifest version.
func magpieOnly(cfg config, want string) int {
	cur := detectMagpieVersion(cfg)
	started := time.Now().Format(time.RFC3339)
	writeState(cfg, updateState{State: "running", Magpie: want, Started: started,
		Percent: 100, Message: fmt.Sprintf("magpie %s → %s", orDash(cur), want)})
	st := updateState{State: "success", Magpie: want, Started: started, Percent: 100,
		Message: fmt.Sprintf("magpie %s", want)}
	if err := upgradeMagpie(cfg, want); err != nil {
		st.State = "failed"
		st.Magpie = cur
		st.Message = fmt.Sprintf("magpie 仍是 %s", orDash(cur))
		st.Error = fmt.Sprintf("magpie 升级失败：%v", err)
		st.Finished = time.Now().Format(time.RFC3339)
		writeState(cfg, st)
		fmt.Fprintln(os.Stderr, "magpie 升级失败:", err)
		return 1
	}
	st.Finished = time.Now().Format(time.RFC3339)
	if got := detectMagpieVersion(cfg); got != "" {
		st.Magpie = got
		st.Message = fmt.Sprintf("magpie %s", got)
	}
	writeState(cfg, st)
	fmt.Println("magpie upgraded to", want)
	return 0
}

func cmdRollback(cfg config, foreground bool) int {
	if !isRoot() {
		fmt.Fprintln(os.Stderr, "rollback 需要 root")
		return 1
	}
	if foreground {
		writeState(cfg, updateState{State: "rolling_back",
			Started: time.Now().Format(time.RFC3339), Message: "nk-rollback running"})
		cmd := exec.Command(cfg.upgrade, "nk-rollback")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err := cmd.Run()
		st := updateState{State: "rolled_back", Started: time.Now().Format(time.RFC3339),
			Finished: time.Now().Format(time.RFC3339), Message: "rolled back"}
		if err != nil {
			st.State = "failed"
			st.Error = err.Error()
		}
		writeState(cfg, st)
		return exitCode(err)
	}
	unit := newUnit()
	writeState(cfg, updateState{State: "rolling_back", Unit: unit,
		Started: time.Now().Format(time.RFC3339), Message: "nk-rollback running"})
	if err := startUnit(cfg, unit, selfPath(), "run-rollback", unit); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("rollback started: %s\n", unit)
	return 0
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, err)
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return 1
}

func usage() {
	fmt.Fprintf(os.Stderr, `用法:
  nokeyout-update check
  nokeyout-update status
  nokeyout-update install [--foreground] [version]
  nokeyout-update rollback [--foreground]

install 在部署 NoKeyOut 之后会把 magpie 升到 manifest 指定的版本（NoKeyOut 已最新时
只升 magpie）；magpie 由 nk-deploy 的 update-magpie* 脚本自拉自验并自带回滚。

环境:
  NOKEYOUT_RELEASE_URL        manifest 地址（默认 %s）
  NOKEYOUT_RELEASE_PUBKEY     发布公钥（默认 %s）
  NOKEYOUT_UPDATE_DIR         下载暂存目录
  NOKEYOUT_UPGRADE_BIN        nk-deploy wrapper
  NOKEYOUT_UPDATE_PROXY       下载走的代理（http://127.0.0.1:10808 这类 http 代理，不支持 socks）
  NOKEYOUT_UPDATE_MIRRORS     备用下载源前缀，逗号分隔（如 https://ghfast.top/）
  NOKEYOUT_UPDATE_ATTEMPTS    每个下载源的重试次数（默认 %d）
  NOKEYOUT_UPDATE_RETRY_SECONDS  首次重试等待秒数（默认 2，指数退避）
  NOKEYOUT_MAGPIE_TIMEOUT_SECONDS 升级 magpie 的总超时（默认 1200）
  NOKEYOUT_UPDATE_ENV         以上变量的文件版（默认 %s；面板经 sudo 调用时会丢环境变量）

断点续传：下载中的文件保留为 <名称>.tmp，网络中断后下次 install 从断点继续。
`, defaultManifest, defaultPubKey, defaultAttempts, defaultEnvFile)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cfg := loadConfig()
	switch os.Args[1] {
	case "check":
		os.Exit(cmdCheck(cfg))
	case "status":
		os.Exit(cmdStatus(cfg))
	case "install":
		fs := flag.NewFlagSet("install", flag.ExitOnError)
		fg := fs.Bool("foreground", false, "同步执行 nk-deploy（默认 systemd-run 独立 unit）")
		fs.Parse(os.Args[2:])
		os.Exit(cmdInstall(cfg, fs.Args(), *fg))
	case "rollback":
		fs := flag.NewFlagSet("rollback", flag.ExitOnError)
		fg := fs.Bool("foreground", false, "同步执行 nk-rollback")
		fs.Parse(os.Args[2:])
		os.Exit(cmdRollback(cfg, *fg))
	case "run-deploy":
		os.Exit(cmdRunDeploy(cfg, os.Args[2:]))
	case "run-rollback":
		os.Exit(cmdRunRollback(cfg, os.Args[2:]))
	case "version":
		fmt.Println("0.1.0")
	default:
		usage()
		os.Exit(2)
	}
}

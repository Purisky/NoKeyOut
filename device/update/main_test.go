package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSemver(t *testing.T) {
	a := mustVer(t, "0.3.0")
	b := mustVer(t, "0.3.1")
	if !a.less(b) || b.less(a) {
		t.Fatal("0.3.0 should be less than 0.3.1")
	}
	if mustVer(t, "v1.2.3-rc1").String() != "1.2.3" {
		t.Fatal("suffix should be ignored")
	}
	if _, err := parseSemver("1.2"); err == nil {
		t.Fatal("1.2 should fail")
	}
}

func mustVer(t *testing.T, s string) semver {
	t.Helper()
	v, err := parseSemver(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCheckVerifiesSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "release.pub")
	der, _ := x509.MarshalPKIXPublicKey(pub)
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	versionPath := filepath.Join(dir, "VERSION")
	os.WriteFile(versionPath, []byte("0.3.0\n"), 0o644)

	name := "linux-" + runtime.GOARCH
	m := manifest{
		Schema: 1, Version: "0.3.1", Channel: "stable", MinVersion: "0.2.0",
		Assets: map[string]asset{name: {URL: "https://example.invalid/x.tar.gz", SHA256: strings.Repeat("a", 64), Size: 1}},
	}
	raw, _ := json.Marshal(m)
	sig := ed25519.Sign(priv, raw)

	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.json", func(w http.ResponseWriter, r *http.Request) { w.Write(raw) })
	mux.HandleFunc("/manifest.json.sig", func(w http.ResponseWriter, r *http.Request) { w.Write(sig) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := config{
		manifestURL: srv.URL + "/manifest.json",
		pubKey:      pubPath,
		versionFile: versionPath,
		allowHTTP:   true,
	}
	res, _, err := check(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Latest != "0.3.1" || res.Current != "0.3.0" {
		t.Fatalf("check = %+v", res)
	}

	// Tamper with the manifest: same signature must be rejected.
	raw2 := append([]byte{}, raw...)
	raw2[len(raw2)-2] ^= 1
	mux.HandleFunc("/bad.json", func(w http.ResponseWriter, r *http.Request) { w.Write(raw2) })
	mux.HandleFunc("/bad.json.sig", func(w http.ResponseWriter, r *http.Request) { w.Write(sig) })
	cfg.manifestURL = srv.URL + "/bad.json"
	if _, _, err := check(cfg); err == nil || !strings.Contains(err.Error(), "签名") {
		t.Fatalf("tampered manifest accepted: %v", err)
	}
}

func TestLoadPublicKeysDirectory(t *testing.T) {
	dir := t.TempDir()
	for i := range 2 {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, _ := x509.MarshalPKIXPublicKey(pub)
		path := filepath.Join(dir, string(rune('a'+i))+".pub")
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := loadPublicKeys(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Fatalf("got %d keys", len(keys))
	}
}

func TestSafeTarName(t *testing.T) {
	for _, ok := range []string{
		"https://x/nokeyout-0.3.1-linux-arm64.tar.gz",
		"https://x/nokeyout-0.3.1.tar.gz?token=1",
	} {
		if _, err := safeTarName(ok); err != nil {
			t.Errorf("safeTarName(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{
		"https://x/evil.tar.gz",
		"https://x/nokeyout-0.3.1.tar.gz/../evil",
		"https://x/nokeyout-0.3.1.txt",
	} {
		if _, err := safeTarName(bad); err == nil {
			t.Errorf("safeTarName(%q) should fail", bad)
		}
	}
}

func TestValidateManifestRejectsBadAssets(t *testing.T) {
	m := manifest{Schema: 1, Version: "0.3.1", Assets: map[string]asset{
		"linux-arm64": {URL: "https://x/a.tar.gz", SHA256: "xyz"},
	}}
	if err := validateManifest(m); err == nil {
		t.Fatal("bad sha256 accepted")
	}
}

func TestDownloadAssetReportsProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("nokeyout"), 1<<17) // 1 MiB
	sum := sha256.Sum256(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := config{updateDir: dir, stateFile: filepath.Join(dir, "state.json"), allowHTTP: true}
	rawURL := srv.URL + "/nokeyout-9.9.9-linux-arm64.tar.gz"
	a := asset{URL: rawURL, Size: int64(len(payload)), SHA256: hex.EncodeToString(sum[:])}
	started := "2026-11-16T00:00:00Z"
	got, err := downloadAsset(cfg, a, rawURL, "9.9.9", started)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(got) != "nokeyout-9.9.9-linux-arm64.tar.gz" {
		t.Fatalf("unexpected download path %q", got)
	}
	b, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, payload) {
		t.Fatal("downloaded bytes differ from payload")
	}
	st := readState(cfg)
	if st.State != "verifying" {
		t.Fatalf("state = %q, want verifying", st.State)
	}
	if st.Started != started {
		t.Fatalf("started = %q, want %q", st.Started, started)
	}
	if st.Total != int64(len(payload)) || st.Downloaded != int64(len(payload)) {
		t.Fatalf("progress = %d/%d, want %d/%d", st.Downloaded, st.Total, len(payload), len(payload))
	}
	if st.Percent != 100 {
		t.Fatalf("percent = %v, want 100", st.Percent)
	}
}

func testAsset(t *testing.T, payload []byte, urls ...string) asset {
	t.Helper()
	sum := sha256.Sum256(payload)
	a := asset{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(payload))}
	if len(urls) > 0 {
		a.URL = urls[0]
		a.Mirrors = urls[1:]
	}
	return a
}

// rangeServer serves payload with Range support; cut>0 closes the connection
// after cut bytes on the first non-range request, mimicking a mid-transfer reset.
func rangeServer(t *testing.T, payload []byte, cut int, gotRange *string) *httptest.Server {
	t.Helper()
	var once = make(chan struct{}, 1)
	once <- struct{}{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); rng != "" && gotRange != nil {
			*gotRange = rng
		}
		start := 0
		if rng := r.Header.Get("Range"); rng != "" {
			var n int
			if _, err := fmt.Sscanf(rng, "bytes=%d-", &n); err == nil {
				start = n
			}
		}
		if start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)-start))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[start:])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if cut > 0 {
			select {
			case <-once:
				_, _ = w.Write(payload[:cut])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Fatal("hijack unsupported")
				}
				conn, _, err := hj.Hijack()
				if err != nil {
					t.Fatal(err)
				}
				_ = conn.Close()
				return
			default:
			}
		}
		_, _ = w.Write(payload)
	}))
}

func TestDownloadAssetResumesAfterReset(t *testing.T) {
	payload := bytes.Repeat([]byte("nokeyout-resume"), 1<<16) // ~1 MiB
	cut := len(payload) / 3
	var gotRange string
	srv := rangeServer(t, payload, cut, &gotRange)
	defer srv.Close()

	dir := t.TempDir()
	cfg := config{updateDir: dir, stateFile: filepath.Join(dir, "state.json"), allowHTTP: true,
		attempts: 4, retry: time.Millisecond}
	rawURL := srv.URL + "/nokeyout-9.9.9-linux-arm64.tar.gz"
	a := testAsset(t, payload, rawURL)
	got, err := downloadAsset(cfg, a, rawURL, "9.9.9", "2026-11-29T00:00:00Z")
	if err != nil {
		t.Fatalf("download after reset: %v", err)
	}
	if want := "bytes=" + strconv.Itoa(cut) + "-"; gotRange != want {
		t.Fatalf("resume Range = %q, want %q", gotRange, want)
	}
	b, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, payload) {
		t.Fatal("resumed file differs from payload")
	}
}

func TestDownloadAssetFallsBackToMirror(t *testing.T) {
	payload := bytes.Repeat([]byte("mirror"), 1<<15)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer primary.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer mirror.Close()

	dir := t.TempDir()
	cfg := config{updateDir: dir, stateFile: filepath.Join(dir, "state.json"), allowHTTP: true, attempts: 2, retry: time.Millisecond}
	rawURL := primary.URL + "/nokeyout-9.9.9-linux-arm64.tar.gz"
	a := testAsset(t, payload, rawURL, mirror.URL+"/nokeyout-9.9.9-linux-arm64.tar.gz")
	got, err := downloadAsset(cfg, a, rawURL, "9.9.9", "2026-11-29T00:00:00Z")
	if err != nil {
		t.Fatalf("mirror fallback: %v", err)
	}
	b, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, payload) {
		t.Fatal("mirror bytes differ")
	}
}

func TestDownloadAssetRejectsBadHash(t *testing.T) {
	payload := bytes.Repeat([]byte("ok"), 1<<12)
	bad := bytes.Repeat([]byte("ba"), 1<<12)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(bad)))
		_, _ = w.Write(bad)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := config{updateDir: dir, stateFile: filepath.Join(dir, "state.json"), allowHTTP: true, attempts: 1}
	rawURL := srv.URL + "/nokeyout-9.9.9-linux-arm64.tar.gz"
	a := testAsset(t, payload, rawURL)
	if _, err := downloadAsset(cfg, a, rawURL, "9.9.9", ""); err == nil {
		t.Fatal("bad sha256 accepted")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tar.gz") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover asset %q after hash mismatch", e.Name())
		}
	}
}

func TestCandidateURLsPrefersManifestOrder(t *testing.T) {
	cfg := config{mirrors: []string{"https://ghfast.top/", "https://gh-proxy.com"}}
	a := asset{URL: "https://github.com/x/nokeyout-1.0.0-linux-arm64.tar.gz",
		Mirrors: []string{"https://mirror.example/x.tar.gz"}}
	got := candidateURLs(cfg, a, a.URL)
	want := []string{
		a.URL,
		"https://mirror.example/x.tar.gz",
		"https://ghfast.top/https://github.com/x/nokeyout-1.0.0-linux-arm64.tar.gz",
		"https://gh-proxy.com/https://github.com/x/nokeyout-1.0.0-linux-arm64.tar.gz",
	}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidate[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestLoadConfigReadsUpdateEnvFile(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "update.env")
	body := "# comment\nexport NOKEYOUT_UPDATE_PROXY='http://127.0.0.1:10808'\nNOKEYOUT_UPDATE_MIRRORS=https://ghfast.top/, https://gh-proxy.com\nNOKEYOUT_UPDATE_ATTEMPTS=3\n"
	if err := os.WriteFile(envFile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOKEYOUT_UPDATE_ENV", envFile)
	t.Setenv("NOKEYOUT_UPDATE_DIR", filepath.Join(dir, "upd"))
	for _, k := range []string{"NOKEYOUT_UPDATE_PROXY", "NOKEYOUT_UPDATE_MIRRORS", "NOKEYOUT_UPDATE_ATTEMPTS", "NOKEYOUT_UPDATE_STATE"} {
		t.Setenv(k, "")
	}
	cfg := loadConfig()
	if cfg.proxy != "http://127.0.0.1:10808" {
		t.Fatalf("proxy = %q", cfg.proxy)
	}
	if len(cfg.mirrors) != 2 || cfg.mirrors[1] != "https://gh-proxy.com" {
		t.Fatalf("mirrors = %v", cfg.mirrors)
	}
	if cfg.attempts != 3 {
		t.Fatalf("attempts = %d", cfg.attempts)
	}
	if cfg.stateFile != filepath.Join(dir, "upd", "state.json") {
		t.Fatalf("stateFile = %q", cfg.stateFile)
	}
}

func TestProxyFuncRejectsSocks(t *testing.T) {
	if fn := proxyFunc(config{proxy: "socks5://127.0.0.1:10808"}); fn != nil {
		t.Fatal("socks5 proxy should be rejected instead of silently failing")
	}
	if fn := proxyFunc(config{proxy: "127.0.0.1:10808"}); fn == nil {
		t.Fatal("bare host:port should be treated as an http proxy")
	}
}

func TestMagpieWant(t *testing.T) {
	cases := []struct {
		manifest, current, want string
	}{
		{"0.1.5057", "0.1.4678", "0.1.5057"},
		{"v0.1.5057", "0.1.4678", "0.1.5057"},
		{"0.1.5057", "v0.1.5057", ""},
		{"0.1.5057", "0.1.6000", ""},
		{"0.1.5057", "", "0.1.5057"},
		{"", "0.1.4678", ""},
		{"nope", "0.1.4678", ""},
		{"0.1.5057", "garbage", "0.1.5057"},
	}
	for _, c := range cases {
		if got := magpieWant(manifest{Magpie: c.manifest}, c.current); got != c.want {
			t.Fatalf("magpieWant(%q, %q) = %q, want %q", c.manifest, c.current, got, c.want)
		}
	}
}

func TestDetectMagpieVersionFromLockFile(t *testing.T) {
	saved := magpieProbes
	magpieProbes = nil
	t.Cleanup(func() { magpieProbes = saved })
	dir := t.TempDir()
	lock := filepath.Join(dir, "last-good-version")
	if err := os.WriteFile(lock, []byte("v0.1.4678\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := detectMagpieVersion(config{magpieFile: lock}); got != "0.1.4678" {
		t.Fatalf("detectMagpieVersion = %q", got)
	}
	if got := detectMagpieVersion(config{magpieFile: filepath.Join(dir, "missing")}); got != "" {
		t.Fatalf("missing lock file should yield empty version, got %q", got)
	}
}

func TestValidateManifestRejectsBadMagpie(t *testing.T) {
	m := manifest{Schema: 1, Version: "0.3.1", Magpie: "latest", Assets: map[string]asset{
		"linux-arm64": {URL: "https://x/a.tar.gz", SHA256: strings.Repeat("a", 64)},
	}}
	if err := validateManifest(m); err == nil {
		t.Fatal("bad magpie version accepted")
	}
}

// A magpie failure must not turn a finished NoKeyOut deploy into a failure:
// the panel should show "deployed" plus the warning.
func TestDeployMsgReportsMagpieFailure(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "last-good-version")
	if err := os.WriteFile(lock, []byte("v0.1.4678\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config{updateDir: dir, stateFile: filepath.Join(dir, "state.json"),
		magpieFile: lock, upgrade: filepath.Join(dir, "no-such-nk-deploy")}
	st := updateState{State: "success", Version: "0.4.28", Started: "2026-11-29T00:00:00Z"}
	msg := deployMsg(cfg, "0.4.28", "0.1.5057", &st)
	if !strings.Contains(msg, "magpie 仍是 0.1.4678") {
		t.Fatalf("message = %q", msg)
	}
	if st.State != "success" || !strings.Contains(st.Error, "magpie 升级失败") {
		t.Fatalf("state=%q error=%q", st.State, st.Error)
	}
	if st.Magpie != "0.1.4678" {
		t.Fatalf("magpie field should keep the running build on failure, got %q", st.Magpie)
	}
}

func TestDeployMsgSkipsUpToDateMagpie(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "last-good-version")
	if err := os.WriteFile(lock, []byte("0.1.5057\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config{updateDir: dir, stateFile: filepath.Join(dir, "state.json"),
		magpieFile: lock, upgrade: filepath.Join(dir, "no-such-nk-deploy")}
	st := updateState{State: "success", Version: "0.4.28"}
	if msg := deployMsg(cfg, "0.4.28", "0.1.5057", &st); msg != "已部署 0.4.28 · magpie 0.1.5057" {
		t.Fatalf("message = %q", msg)
	}
	if st.Error != "" {
		t.Fatalf("unexpected error %q", st.Error)
	}
}

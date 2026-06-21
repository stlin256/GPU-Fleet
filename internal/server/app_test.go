package server

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpufleet/internal/auth"
	"gpufleet/internal/model"
	"gpufleet/internal/version"
)

func TestStaticDashboardRouting(t *testing.T) {
	root := t.TempDir()
	webDir := filepath.Join(root, "web")
	assetDir := filepath.Join(webDir, "assets")
	if err := os.MkdirAll(assetDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<!doctype html><div id=\"root\">react-root</div>"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetDir, "app.js"), []byte("console.log('ok')"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}

	app := newTestApp(t, root, webDir)
	handler := app.Handler()

	assertStatusAndBody(t, handler, "/", http.StatusOK, "react-root")
	assertStatusAndBody(t, handler, "/assets/app.js", http.StatusOK, "console.log")
	assertStatusAndBody(t, handler, "/devices/local-dev", http.StatusOK, "react-root")
	assertStatusAndBody(t, handler, "/api/v1/unknown", http.StatusNotFound, `"not found"`)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if csp := rec.Header().Get("Content-Security-Policy"); strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Fatalf("web/dist responses should not allow inline scripts, got CSP %q", csp)
	}

	req = httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.URL.Path = "/../secret.txt"
	rec = httptest.NewRecorder()
	if !app.serveWebDist(rec, req) {
		t.Fatal("expected static handler to handle traversal attempt")
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected traversal attempt to return 404, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "outside") {
		t.Fatal("static handler served a file outside web dir")
	}
}

func TestBuiltInDashboardFallback(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	body := responseBody(t, app.Handler(), "/", http.StatusOK)
	for _, want := range []string{
		"GPUFleet",
		"服务设置",
		"settings-page",
		"服务状态",
		"密码更改",
		"端口配置",
		"HTTPS 证书",
		"数据库下载",
		"下载诊断包",
		"在线更新",
		"settings-update",
		"版本与变更",
		"/api/v1/version",
		"最近变更",
		"正在读取版本信息",
		"stlin256",
		"https://github.com/stlin256/GPU-Fleet",
		"配置引导",
		"gpu-trend-tile",
		"sparkline-wrap",
		"spark-tooltip",
		"offline-mask",
		"data-device-color",
		"deviceBorderColor",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("built-in dashboard should contain %q", want)
		}
	}
	if strings.Contains(body, "用户名") {
		t.Fatal("built-in dashboard should use password-only login")
	}
	for _, old := range []string{`class="meter"`, ".meter {"} {
		if strings.Contains(body, old) {
			t.Fatalf("built-in dashboard should not contain old meter UI %q", old)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Fatalf("fallback dashboard should keep inline script compatibility, got CSP %q", csp)
	}
}

func TestVersionAPIRequiresSession(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()

	doJSON(t, handler, http.MethodGet, "/api/v1/version", nil, nil, http.StatusUnauthorized, nil)

	var info version.ReleaseInfo
	doJSON(t, handler, http.MethodGet, "/api/v1/version", nil, loginCookie(t, handler), http.StatusOK, &info)
	if info.Product != version.Product || info.Version != version.Version || info.Author != "stlin256" || info.Repository != "https://github.com/stlin256/GPU-Fleet" {
		t.Fatalf("unexpected version response: %+v", info)
	}
	if len(info.Changelog) == 0 || info.Changelog[0].Version != info.Version || info.Changelog[0].Title == "" {
		t.Fatalf("expected current changelog entry in version response: %+v", info.Changelog)
	}
}

func TestAdminWriteRequiresSameOrigin(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/guest", bytes.NewReader([]byte(`{"enabled":true}`)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected missing origin to be rejected, got %d with body %q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/guest", bytes.NewReader([]byte(`{"enabled":true}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected cross-origin request to be rejected, got %d with body %q", rec.Code, rec.Body.String())
	}

	doJSON(t, handler, http.MethodPost, "/api/v1/admin/guest", map[string]bool{"enabled": true}, cookie, http.StatusOK, nil)
}

func TestVersionAPIReadsRepoChangelog(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "CHANGELOG.md"), []byte(`# Changelog

## [0.1.7] - 2026-06-06

### Title / 标题

- zh-CN: 仓库变更记录
- en-US: Repository changelog

### Fixed / 修复

- zh-CN: 设置页读取最新仓库 changelog。
- en-US: Settings reads the latest repository changelog.
`), 0600); err != nil {
		t.Fatal(err)
	}
	app := newTestAppWithRepo(t, root, filepath.Join(root, "missing-web"), repoDir)
	handler := app.Handler()

	var info version.ReleaseInfo
	doJSON(t, handler, http.MethodGet, "/api/v1/version", nil, loginCookie(t, handler), http.StatusOK, &info)
	if len(info.Changelog) == 0 || info.Changelog[0].Title != "仓库变更记录" || info.Changelog[0].TitleEN != "Repository changelog" {
		t.Fatalf("expected repo changelog in version response, got %+v", info.Changelog)
	}
}

func TestUpdateAPIRequiresSessionAndHandlesUnsupportedRepo(t *testing.T) {
	root := t.TempDir()
	app := newTestAppWithRepo(t, root, filepath.Join(root, "missing-web"), filepath.Join(root, "not-a-repo"))
	handler := app.Handler()

	doJSON(t, handler, http.MethodGet, "/api/v1/admin/update/status", nil, nil, http.StatusUnauthorized, nil)
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/apply", nil, nil, http.StatusUnauthorized, nil)

	cookie := loginCookie(t, handler)
	var status updateStatus
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/update/status", nil, cookie, http.StatusOK, &status)
	if status.Supported || status.Available || status.Message == "" {
		t.Fatalf("expected unsupported update status for non-repo dir, got %+v", status)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/apply", nil, cookie, http.StatusBadRequest, nil)
}

func TestGitFailureMessageKeepsDiagnosticDetail(t *testing.T) {
	raw := "fetch --quiet --prune: fatal: unable to access 'https://github.com/stlin256/GPU-Fleet.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated."
	message := gitFailureMessage("fetch", raw, "")
	if !strings.Contains(message, "TLS") || !strings.Contains(message, "更新代理") {
		t.Fatalf("expected actionable TLS/proxy message, got %q", message)
	}
	status := updateStatus{Supported: true, Upstream: "origin/main", Failed: true, Message: message, Detail: raw}
	if updateMessage(status) != message || status.Detail != raw {
		t.Fatalf("expected friendly message and raw detail to be preserved, got %+v", status)
	}
}

func TestAutoUpdateConfigDefaultsOnAndCanBeDisabled(t *testing.T) {
	if !(ServiceConfig{}).AutoUpdateOn() {
		t.Fatal("missing auto update config should default to enabled")
	}
	disabled := false
	if (ServiceConfig{AutoUpdateEnabled: &disabled}).AutoUpdateOn() {
		t.Fatal("explicit false auto update config should disable checks")
	}
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var response struct {
		Service serviceStatus `json:"service"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]bool{"auto_update_enabled": false}, cookie, http.StatusOK, &response)
	if response.Service.AutoUpdateEnabled {
		t.Fatalf("expected auto update to be disabled, got %+v", response.Service)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]bool{"auto_update_enabled": true}, cookie, http.StatusOK, &response)
	if !response.Service.AutoUpdateEnabled {
		t.Fatalf("expected auto update to be enabled, got %+v", response.Service)
	}
}

func TestTelemetryReportUsesAnonymousAggregates(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	if err := app.meta.UpdateHeartbeat("local-dev", func(device *Device) {
		device.Hostname = "private-host"
		device.OS = "linux"
		device.GPUCount = 3
	}); err != nil {
		t.Fatal(err)
	}
	disabled, _, err := app.meta.CreateDevice("disabled-host")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.meta.UpdateHeartbeat(disabled.ID, func(device *Device) {
		device.Hostname = "disabled-private-host"
		device.OS = "windows"
		device.GPUCount = 8
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.meta.SetDeviceEnabled(disabled.ID, false); err != nil {
		t.Fatal(err)
	}

	report, err := app.buildTelemetryReport(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if report.InstallIDHash == "" || strings.Contains(report.InstallIDHash, app.meta.TelemetryState().InstallID) {
		t.Fatalf("expected hashed install id, got %+v", report)
	}
	if report.ClientsTotal != 2 || report.ClientsActive7 != 1 || report.GPUsTotal != 11 || report.GPUsActive7 != 3 {
		t.Fatalf("unexpected telemetry counts: %+v", report)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, sensitive := range []string{"local-dev", disabled.ID, "private-host", "disabled-private-host"} {
		if strings.Contains(string(raw), sensitive) {
			t.Fatalf("telemetry report leaked %q: %s", sensitive, raw)
		}
	}
}

func TestTelemetryRunSubmitsAndRecordsState(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	app.config.TelemetryInterval = time.Hour
	var received telemetryReport
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST, got %s", r.Method)
		}
		if !strings.HasPrefix(r.UserAgent(), "GPUFleet/") {
			t.Fatalf("unexpected user agent %q", r.UserAgent())
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer endpoint.Close()
	app.config.TelemetryEndpoint = endpoint.URL

	now := time.Now().UTC()
	if !app.runTelemetryIfDue(now) {
		t.Fatal("expected telemetry run to submit report")
	}
	state := app.meta.TelemetryState()
	if state.LastSuccessAt.IsZero() || state.NextReportAfter.IsZero() || state.LastError != "" {
		t.Fatalf("expected successful telemetry state, got %+v", state)
	}
	if received.SchemaVersion != 1 || received.InstallIDHash == "" || received.Version != version.Version {
		t.Fatalf("unexpected received telemetry report: %+v", received)
	}
	if app.runTelemetryIfDue(now.Add(time.Minute)) {
		t.Fatal("expected second telemetry run to wait until next report window")
	}
}

func TestTelemetryReportUsesConfiguredProxy(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))

	proxyHit := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		if r.Method != http.MethodPost {
			t.Fatalf("expected proxied POST, got %s", r.Method)
		}
		if got := r.URL.String(); got != "http://telemetry.invalid/v1/report" {
			t.Fatalf("unexpected proxied telemetry URL %q", got)
		}
		if !strings.HasPrefix(r.UserAgent(), "GPUFleet/") {
			t.Fatalf("unexpected user agent %q", r.UserAgent())
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer proxy.Close()

	if _, err := app.meta.UpdateProxy(proxy.URL); err != nil {
		t.Fatal(err)
	}
	app.config.TelemetryEndpoint = "http://telemetry.invalid/v1/report"
	err := app.submitTelemetryReport(telemetryReport{
		SchemaVersion:  1,
		InstallIDHash:  "sha256:" + strings.Repeat("a", 64),
		Version:        version.Version,
		ServerOS:       "linux",
		ServerArch:     "amd64",
		ClientsTotal:   1,
		ClientsActive7: 1,
		GPUsTotal:      4,
		GPUsActive7:    4,
		ReportedAt:     time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !proxyHit {
		t.Fatal("expected telemetry report to use the configured proxy")
	}
}

func TestTelemetryRetriesPreviousProcessFailureAfterRestart(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	app.config.TelemetryInterval = time.Hour
	now := time.Now().UTC()
	app.startedAt = now.Add(-5 * time.Minute)
	if err := app.meta.RecordTelemetryError(now.Add(-30*time.Minute), now.Add(6*time.Hour), "previous process failed"); err != nil {
		t.Fatal(err)
	}

	var received telemetryReport
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer endpoint.Close()
	app.config.TelemetryEndpoint = endpoint.URL

	if !app.runTelemetryIfDue(now) {
		t.Fatal("expected startup telemetry to retry a previous process failure")
	}
	if received.SchemaVersion != 1 || received.InstallIDHash == "" {
		t.Fatalf("unexpected startup retry report: %+v", received)
	}
	state := app.meta.TelemetryState()
	if state.LastSuccessAt.IsZero() || state.LastError != "" {
		t.Fatalf("expected telemetry retry to record success, got %+v", state)
	}

	secondRoot := t.TempDir()
	second := newTestApp(t, secondRoot, filepath.Join(secondRoot, "missing-web"))
	second.startedAt = now.Add(-30 * time.Minute)
	if err := second.meta.RecordTelemetryError(now.Add(-time.Minute), now.Add(6*time.Hour), "same process failed"); err != nil {
		t.Fatal(err)
	}
	if second.runTelemetryIfDue(now) {
		t.Fatal("expected same-process telemetry failure to keep its retry backoff")
	}
}

func TestSameVersionChangelogSummaryKeepsOnlyNewLines(t *testing.T) {
	beforeRaw := `## [0.1.7] - 2026-06-08

### Changed / 变更

- zh-CN: 已有变更。
- en-US: Existing change.
`
	afterRaw := `## [0.1.7] - 2026-06-08

### Changed / 变更

- zh-CN: 已有变更。
- en-US: Existing change.
- zh-CN: 新增自动更新通知。
- en-US: Added automatic update notices.
`
	before := version.ChangelogFromMarkdown(beforeRaw)
	after := version.ChangelogFromMarkdown(afterRaw)
	zh := newChangelogItems(changelogEntryItems(after[0], false), changelogEntryItems(before[0], false))
	en := newChangelogItems(changelogEntryItems(after[0], true), changelogEntryItems(before[0], true))
	if len(zh) != 1 || zh[0] != "新增自动更新通知。" {
		t.Fatalf("expected only the new Chinese line, got %+v", zh)
	}
	if len(en) != 1 || en[0] != "Added automatic update notices." {
		t.Fatalf("expected only the new English line, got %+v", en)
	}
	zh, en = updateSummaryFromChangelog(beforeRaw, afterRaw)
	if len(zh) != 1 || zh[0] != "新增自动更新通知。" || len(en) != 1 || en[0] != "Added automatic update notices." {
		t.Fatalf("expected changelog summary to keep changed lines, got zh=%+v en=%+v", zh, en)
	}
	zh, en = updateSummaryFallback(nil, nil)
	if zh[0] != "无更新说明" || en[0] != "No update notes." {
		t.Fatalf("expected no-notes fallback, got zh=%+v en=%+v", zh, en)
	}
	if updateMonitorInterval(true) != 30*time.Minute || updateMonitorInterval(false) != time.Hour {
		t.Fatalf("unexpected update monitor intervals")
	}
}

func TestUpdateAPIReportsAndPullsFastForwardUpdates(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git executable is not available")
	}
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	source := filepath.Join(root, "source")
	local := filepath.Join(root, "local")

	git(t, root, "init", "--bare", remote)
	if err := os.MkdirAll(source, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, source, "init")
	git(t, source, "checkout", "-b", "main")
	git(t, source, "config", "user.email", "test@example.com")
	git(t, source, "config", "user.name", "GPUFleet Test")
	if err := os.MkdirAll(filepath.Join(source, "cmd", "gpufleet-server"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "cmd", "gpufleet-server", "main.go"), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "version.txt"), []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "CHANGELOG.md"), []byte(`## [0.1.7] - 2026-06-08

### Changed / 变更

- zh-CN: 初始更新说明。
- en-US: Initial update note.
`), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, source, "add", "CHANGELOG.md", "cmd/gpufleet-server/main.go", "version.txt")
	git(t, source, "commit", "-m", "initial")
	git(t, source, "remote", "add", "origin", remote)
	git(t, source, "push", "-u", "origin", "main")
	git(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")
	git(t, root, "clone", remote, local)

	app := newTestAppWithRepo(t, root, filepath.Join(root, "missing-web"), local)
	var buildReq updateBuildRequest
	var restartReq updateRestartRequest
	var buildCalled bool
	var restartCalled bool
	app.updateBuildServer = func(ctx context.Context, req updateBuildRequest) (updateBuildResult, error) {
		buildCalled = true
		buildReq = req
		if err := os.WriteFile(req.OutputPath, []byte("test server binary"), 0700); err != nil {
			return updateBuildResult{}, err
		}
		return updateBuildResult{OutputPath: req.OutputPath, Output: "test build ok"}, nil
	}
	app.updateScheduleRestart = func(req updateRestartRequest) error {
		restartCalled = true
		restartReq = req
		_ = os.Remove(req.NextExe)
		return nil
	}
	app.updateExit = func() {}
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var initial updateStatus
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/update/status", nil, cookie, http.StatusOK, &initial)
	if !initial.Supported || initial.Available || initial.Dirty || initial.Upstream == "" || initial.LocalCommit == "" || initial.RemoteCommit == "" {
		t.Fatalf("unexpected initial update status: %+v", initial)
	}

	if err := os.WriteFile(filepath.Join(source, "version.txt"), []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "CHANGELOG.md"), []byte(`## [0.1.7] - 2026-06-08

### Changed / 变更

- zh-CN: 初始更新说明。
- en-US: Initial update note.
- zh-CN: 手动更新后显示变更内容。
- en-US: Manual updates show release notes after restart.
`), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, source, "add", "CHANGELOG.md", "version.txt")
	git(t, source, "commit", "-m", "update version")
	git(t, source, "push")

	var available updateStatus
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/update/status", nil, cookie, http.StatusOK, &available)
	if !available.Supported || !available.Available || available.Behind != 1 || available.Ahead != 0 {
		t.Fatalf("expected one fast-forward update, got %+v", available)
	}

	var applied updateApplyResponse
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/apply", nil, cookie, http.StatusOK, &applied)
	if !applied.OK || applied.RestartRequired == false || !applied.Restarting || applied.RestartAt.IsZero() || applied.Status.Available || applied.Status.LocalCommit != applied.Status.RemoteCommit {
		t.Fatalf("unexpected update apply response: %+v", applied)
	}
	if applied.TargetCommit != available.RemoteCommit {
		t.Fatalf("expected response target commit %s, got %+v", available.RemoteCommit, applied)
	}
	if !buildCalled || buildReq.RemoteCommit != available.RemoteCommit || buildReq.OutputPath == "" {
		t.Fatalf("expected update build hook to run for remote commit %s, got called=%v req=%+v", available.RemoteCommit, buildCalled, buildReq)
	}
	if !restartCalled || restartReq.CurrentExe == "" || restartReq.NextExe == "" || restartReq.PID <= 0 {
		t.Fatalf("expected update restart hook to run, got called=%v req=%+v", restartCalled, restartReq)
	}
	if !applied.DependencyStatus.OK || applied.DependencyStatus.Platform == "" {
		t.Fatalf("expected dependency status in update response, got %+v", applied.DependencyStatus)
	}
	assertAuditType(t, app, "server_update_requested")
	assertAuditType(t, app, "server_update_scheduled")
	raw, err := os.ReadFile(filepath.Join(local, "version.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "v2" {
		t.Fatalf("expected local checkout to be updated to v2, got %q", raw)
	}
	var noticeResponse struct {
		Notice *UpdateNotice `json:"notice"`
	}
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/update/notice", nil, cookie, http.StatusOK, &noticeResponse)
	if noticeResponse.Notice == nil || noticeResponse.Notice.Kind != "update" {
		t.Fatalf("expected manual update notice, got %+v", noticeResponse.Notice)
	}
	if len(noticeResponse.Notice.Summary) != 1 || noticeResponse.Notice.Summary[0] != "手动更新后显示变更内容。" {
		t.Fatalf("expected manual update notice summary, got %+v", noticeResponse.Notice.Summary)
	}
	if len(noticeResponse.Notice.SummaryEN) != 1 || noticeResponse.Notice.SummaryEN[0] != "Manual updates show release notes after restart." {
		t.Fatalf("expected manual update notice English summary, got %+v", noticeResponse.Notice.SummaryEN)
	}

	if err := os.WriteFile(filepath.Join(local, "dirty.txt"), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	var dirty updateStatus
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/update/status", nil, cookie, http.StatusOK, &dirty)
	if !dirty.Dirty {
		t.Fatalf("expected dirty worktree to be reported, got %+v", dirty)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/apply", nil, cookie, http.StatusConflict, nil)
	assertAuditType(t, app, "server_update_blocked")

	var forced updateApplyResponse
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/apply", map[string]bool{"force_clean": true}, cookie, http.StatusOK, &forced)
	if !forced.OK || forced.RestartRequired {
		t.Fatalf("expected forced clean update to stash dirty worktree and find no pending update, got %+v", forced)
	}
	if out := git(t, local, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Fatalf("expected force clean to leave worktree clean, got %q", out)
	}
	if out := git(t, local, "stash", "list"); !strings.Contains(out, "gpufleet-update-force-") {
		t.Fatalf("expected force clean to create a recoverable stash, got %q", out)
	}
	assertAuditType(t, app, "server_update_worktree_stashed")
}

func TestUpdateAPIRebuildsWhenRunningBinaryIsOutdated(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git executable is not available")
	}
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	source := filepath.Join(root, "source")
	local := filepath.Join(root, "local")

	git(t, root, "init", "--bare", remote)
	if err := os.MkdirAll(filepath.Join(source, "cmd", "gpufleet-server"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source, "internal", "version"), 0755); err != nil {
		t.Fatal(err)
	}
	git(t, source, "init")
	git(t, source, "checkout", "-b", "main")
	git(t, source, "config", "user.email", "test@example.com")
	git(t, source, "config", "user.name", "GPUFleet Test")
	if err := os.WriteFile(filepath.Join(source, "cmd", "gpufleet-server", "main.go"), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "internal", "version", "version.go"), []byte("package version\n\nvar (\n\tVersion = \"9.9.9\"\n)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "CHANGELOG.md"), []byte(`## [0.1.7] - 2026-06-08

### Changed / 变更

- zh-CN: 初始二进制说明。
- en-US: Initial binary note.
`), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, source, "add", "CHANGELOG.md", "cmd/gpufleet-server/main.go", "internal/version/version.go")
	git(t, source, "commit", "-m", "initial")
	initialCommit := strings.TrimSpace(git(t, source, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(source, "CHANGELOG.md"), []byte(`## [0.1.7] - 2026-06-08

### Changed / 变更

- zh-CN: 初始二进制说明。
- en-US: Initial binary note.
- zh-CN: 二进制落后重建后显示说明。
- en-US: Rebuilds for stale binaries show update notes.
`), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, source, "add", "CHANGELOG.md")
	git(t, source, "commit", "-m", "update changelog")
	git(t, source, "remote", "add", "origin", remote)
	git(t, source, "push", "-u", "origin", "main")
	git(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")
	git(t, root, "clone", remote, local)

	oldCommit := version.Commit
	version.Commit = initialCommit
	defer func() { version.Commit = oldCommit }()

	app := newTestAppWithRepo(t, root, filepath.Join(root, "missing-web"), local)
	var buildReq updateBuildRequest
	var restartReq updateRestartRequest
	app.updateBuildServer = func(ctx context.Context, req updateBuildRequest) (updateBuildResult, error) {
		buildReq = req
		if err := os.WriteFile(req.OutputPath, []byte("rebuilt binary"), 0700); err != nil {
			return updateBuildResult{}, err
		}
		return updateBuildResult{OutputPath: req.OutputPath, Output: "rebuild ok"}, nil
	}
	app.updateScheduleRestart = func(req updateRestartRequest) error {
		restartReq = req
		_ = os.Remove(req.NextExe)
		return nil
	}
	app.updateExit = func() {}
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var status updateStatus
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/update/status", nil, cookie, http.StatusOK, &status)
	if !status.Supported || status.Available || !status.BinaryOutdated || status.RepoVersion != "9.9.9" {
		t.Fatalf("expected outdated binary status without remote update, got %+v", status)
	}

	var applied updateApplyResponse
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/apply", nil, cookie, http.StatusOK, &applied)
	if !applied.OK || !applied.RestartRequired || !applied.Restarting || applied.RestartAt.IsZero() {
		t.Fatalf("expected rebuild restart response, got %+v", applied)
	}
	if applied.TargetCommit != status.LocalCommit {
		t.Fatalf("expected rebuild response target commit %s, got %+v", status.LocalCommit, applied)
	}
	if buildReq.RemoteCommit != status.LocalCommit {
		t.Fatalf("expected rebuild from local commit %q, got %+v", status.LocalCommit, buildReq)
	}
	if restartReq.CurrentExe == "" || restartReq.NextExe == "" || restartReq.PID <= 0 || !restartReq.ReplaceExecutable {
		t.Fatalf("expected executable replacement restart, got %+v", restartReq)
	}
	if applied.Notice == nil || len(applied.Notice.Summary) != 1 || applied.Notice.Summary[0] != "二进制落后重建后显示说明。" {
		t.Fatalf("expected rebuild notice summary from running commit, got %+v", applied.Notice)
	}
	if applied.Notice.PreviousCommit != initialCommit {
		t.Fatalf("expected previous commit to use running commit %s, got %+v", initialCommit, applied.Notice)
	}
}

func TestUpdateSupplyChainStatusBlocksUntrustedNetworkRemote(t *testing.T) {
	status := updateStatus{
		Supported:    true,
		Upstream:     "origin/main",
		LocalCommit:  strings.Repeat("1", 40),
		RemoteCommit: strings.Repeat("2", 40),
		Available:    true,
	}
	trusted := updateSupplyChainStatusForRemote(status, "https://github.com/stlin256/GPU-Fleet.git")
	if !trusted.OK || trusted.Blocked || !trusted.RemoteTrusted || trusted.RemoteHost != "github.com" || trusted.RemoteRepository != "stlin256/gpu-fleet" {
		t.Fatalf("expected official HTTPS remote to pass, got %+v", trusted)
	}
	scp := updateSupplyChainStatusForRemote(status, "git@github.com:stlin256/GPU-Fleet.git")
	if !scp.OK || scp.Blocked || !scp.RemoteTrusted || scp.RemoteRepository != "stlin256/gpu-fleet" {
		t.Fatalf("expected official scp remote to pass, got %+v", scp)
	}
	local := updateSupplyChainStatusForRemote(status, filepath.Join(t.TempDir(), "remote.git"))
	if !local.OK || local.Blocked || local.RemoteKind != "local" {
		t.Fatalf("expected local test remote not to be blocked, got %+v", local)
	}
	if remoteNameFromUpstream("origin/main") != "origin" || remoteNameFromUpstream("upstream/release/0.1") != "upstream" || remoteNameFromUpstream("main") != "" {
		t.Fatalf("unexpected upstream remote parsing")
	}

	status.SupplyChain = updateSupplyChainStatusForRemote(status, "https://github.com/other/project.git")
	if !status.SupplyChain.Blocked || status.SupplyChain.OK {
		t.Fatalf("expected untrusted network remote to be blocked, got %+v", status.SupplyChain)
	}
	app := newTestApp(t, t.TempDir(), filepath.Join(t.TempDir(), "missing-web"))
	_, code, message := app.applyUpdateLockedWithStatus(context.Background(), false, status, time.Now().UTC(), false)
	if code != http.StatusPreconditionFailed || !strings.Contains(message, "supply-chain") {
		t.Fatalf("expected supply-chain precondition failure, got code=%d message=%q", code, message)
	}
}

func TestUpdateSupplyChainStatusRequiresExactTargetCommit(t *testing.T) {
	status := updateStatus{
		Supported:    true,
		Upstream:     "origin/main",
		LocalCommit:  strings.Repeat("1", 40),
		RemoteCommit: "origin/main",
		Available:    true,
	}
	status.SupplyChain = updateSupplyChainStatusForRemote(status, "https://github.com/stlin256/GPU-Fleet.git")
	if !status.SupplyChain.Blocked || status.SupplyChain.ExactTargetCommit {
		t.Fatalf("expected non-exact update target to be blocked, got %+v", status.SupplyChain)
	}
	app := newTestApp(t, t.TempDir(), filepath.Join(t.TempDir(), "missing-web"))
	_, code, message := app.applyUpdateLockedWithStatus(context.Background(), false, status, time.Now().UTC(), false)
	if code != http.StatusPreconditionFailed || !strings.Contains(message, "commit") {
		t.Fatalf("expected exact-target precondition failure, got code=%d message=%q", code, message)
	}
}

func TestRestartScriptsWaitBeforeReplacingExecutable(t *testing.T) {
	req := updateRestartRequest{
		CurrentExe:        "/opt/gpufleet/gpufleet-server",
		NextExe:           "/opt/gpufleet/gpufleet-server.next",
		BackupExe:         "/opt/gpufleet/gpufleet-server.bak",
		WorkDir:           "/opt/gpufleet/repo",
		PID:               12345,
		RestartAt:         time.Now().UTC().Add(time.Second),
		ReplaceExecutable: true,
	}
	windows := windowsRestartScript(req, "C:\\gpufleet-update.log", "C:\\gpufleet-update.ps1")
	for _, want := range []string{"current process did not exit before replacement", "Move-Item", "Start-Process"} {
		if !strings.Contains(windows, want) {
			t.Fatalf("expected Windows restart script to contain %q:\n%s", want, windows)
		}
	}
	linux := linuxRestartScript(req, "/opt/gpufleet/update.log", "/tmp/gpufleet-update.sh")
	for _, want := range []string{"replaced executable before old process exit", "current process did not exit before restart", "mv -f", "nohup"} {
		if !strings.Contains(linux, want) {
			t.Fatalf("expected Linux restart script to contain %q:\n%s", want, linux)
		}
	}
}

func TestBinaryOutdatedAcceptsShortCommitPrefix(t *testing.T) {
	fullCommit := "0123456789abcdef0123456789abcdef01234567"
	status := updateStatus{
		LocalCommit:    fullCommit,
		RunningCommit:  fullCommit[:7],
		RepoVersion:    "0.1.8",
		RunningVersion: "0.1.8",
	}
	if binaryOutdated(status) {
		t.Fatalf("short running commit prefix should match local commit: %+v", status)
	}
	status.RunningCommit = strings.ToUpper(fullCommit[:12])
	if binaryOutdated(status) {
		t.Fatalf("commit prefix matching should be case-insensitive: %+v", status)
	}
	status.RunningCommit = fullCommit[:6]
	if !binaryOutdated(status) {
		t.Fatalf("ambiguous commit prefixes shorter than 7 chars should not match: %+v", status)
	}
	status.RunningCommit = "fedcba9876543210fedcba9876543210fedcba98"
	if !binaryOutdated(status) {
		t.Fatalf("different running commit should be outdated: %+v", status)
	}
}

func TestRecentUpdateNoticeSuppressesRepeatedAutoRebuild(t *testing.T) {
	now := time.Now().UTC()
	fullCommit := "0123456789abcdef0123456789abcdef01234567"
	status := updateStatus{
		LocalCommit:    fullCommit,
		BinaryOutdated: true,
	}
	notice := &UpdateNotice{
		TargetCommit: fullCommit[:12],
		CompletedAt:  now.Add(-time.Minute),
	}
	if !automaticUpdateRecentlyCompletedForTarget(notice, status, now) {
		t.Fatalf("expected recent same-target update notice to suppress automatic rebuild")
	}
	status.Available = true
	if automaticUpdateRecentlyCompletedForTarget(notice, status, now) {
		t.Fatalf("remote updates should not be suppressed by a stale same-target rebuild notice")
	}
	status.Available = false
	notice.CompletedAt = now.Add(-(updateRestartGrace + time.Second))
	if automaticUpdateRecentlyCompletedForTarget(notice, status, now) {
		t.Fatalf("old update notices should not suppress automatic rebuild")
	}
	notice.CompletedAt = now.Add(-time.Minute)
	notice.TargetCommit = "fedcba9876543210fedcba9876543210fedcba98"
	if automaticUpdateRecentlyCompletedForTarget(notice, status, now) {
		t.Fatalf("different target commits should not suppress automatic rebuild")
	}
}

func TestUpdateRecoveryMarkerSuppressesRecentRetry(t *testing.T) {
	now := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	markerPath := filepath.Join(t.TempDir(), "gpufleet-server.next.recovery")
	if updateRecoveryRecentlyAttempted(markerPath, now) {
		t.Fatalf("missing recovery marker should not suppress retry")
	}
	if err := writeUpdateRecoveryMarker(markerPath, "0123456789abcdef", now); err != nil {
		t.Fatal(err)
	}
	if !updateRecoveryRecentlyAttempted(markerPath, now.Add(time.Minute)) {
		t.Fatalf("recent recovery marker should suppress retry")
	}
	old := now.Add(-(updateRestartGrace + time.Second))
	if err := os.Chtimes(markerPath, old, old); err != nil {
		t.Fatal(err)
	}
	if updateRecoveryRecentlyAttempted(markerPath, now) {
		t.Fatalf("stale recovery marker should allow retry")
	}
}

func TestLinuxRestartScriptReplacesBinaryBeforeWaitingForProcess(t *testing.T) {
	req := updateRestartRequest{
		CurrentExe:        "/opt/gpufleet/gpufleet-server",
		NextExe:           "/opt/gpufleet/gpufleet-server.next",
		Args:              []string{"-addr", "0.0.0.0:9008"},
		WorkDir:           "/opt/gpufleet/repo",
		PID:               1234,
		RestartAt:         time.Now().UTC(),
		ReplaceExecutable: true,
	}
	script := linuxRestartScript(req, "/opt/gpufleet/gpufleet-update-restart.log", "/tmp/gpufleet-update.sh")
	moveIndex := strings.Index(script, "mv -f '/opt/gpufleet/gpufleet-server.next' '/opt/gpufleet/gpufleet-server'")
	waitIndex := strings.Index(script, "while kill -0 1234")
	if moveIndex < 0 || waitIndex < 0 || moveIndex > waitIndex {
		t.Fatalf("expected Linux restart script to replace binary before waiting for old process, got:\n%s", script)
	}
	if !strings.Contains(script, "'/opt/gpufleet/gpufleet-server.bak'") || !strings.Contains(script, "already_running=0") || !strings.Contains(script, "/proc/[0-9]*/exe") {
		t.Fatalf("expected Linux restart script to avoid duplicate process starts, got:\n%s", script)
	}
}

func TestSystemdLinuxRestartReplacesBinaryWithoutHelperStart(t *testing.T) {
	root := t.TempDir()
	current := filepath.Join(root, "gpufleet-server")
	next := current + ".next"
	backup := current + ".bak"
	logPath := filepath.Join(root, updateRestartLogName)
	if err := os.WriteFile(current, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}

	err := scheduleLinuxRestart(updateRestartRequest{
		CurrentExe:        current,
		NextExe:           next,
		BackupExe:         backup,
		PID:               1234,
		ReplaceExecutable: true,
		ManagedBySystemd:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	currentRaw, err := os.ReadFile(current)
	if err != nil {
		t.Fatal(err)
	}
	if string(currentRaw) != "new" {
		t.Fatalf("expected current executable to be replaced before systemd restart, got %q", currentRaw)
	}
	backupRaw, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if string(backupRaw) != "old" {
		t.Fatalf("expected backup executable to keep old binary, got %q", backupRaw)
	}
	if _, err := os.Stat(next); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected next executable to be consumed, err=%v", err)
	}
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logRaw), "nohup") || !strings.Contains(string(logRaw), "systemd-managed restart scheduled") {
		t.Fatalf("expected systemd restart log without helper self-start, got %q", logRaw)
	}
}

func TestRunningUnderSystemdDetectsServiceEnvironment(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("JOURNAL_STREAM", "")
	if runningUnderSystemd() {
		t.Fatalf("empty systemd environment should not be detected")
	}
	t.Setenv("INVOCATION_ID", "test-invocation")
	if !runningUnderSystemd() {
		t.Fatalf("INVOCATION_ID should mark systemd-managed process")
	}
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("JOURNAL_STREAM", "8:12345")
	if !runningUnderSystemd() {
		t.Fatalf("JOURNAL_STREAM should mark systemd-managed process")
	}
}

func TestAdminDeviceLifecycleAndAgentAuth(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var created struct {
		Device deviceView `json:"device"`
		Secret string     `json:"secret"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/devices", map[string]string{"alias": "worker"}, cookie, http.StatusCreated, &created)
	if created.Device.ID == "" || created.Secret == "" {
		t.Fatalf("expected created device and secret, got %+v", created)
	}
	assertSignedHeartbeat(t, handler, created.Device.ID, created.Secret, http.StatusAccepted)

	var disabled struct {
		Device deviceView `json:"device"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/devices/"+created.Device.ID+"/disable", nil, cookie, http.StatusOK, &disabled)
	if disabled.Device.Enabled {
		t.Fatal("expected disabled device")
	}
	assertSignedHeartbeat(t, handler, created.Device.ID, created.Secret, http.StatusForbidden)

	var enabled struct {
		Device deviceView `json:"device"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/devices/"+created.Device.ID+"/enable", nil, cookie, http.StatusOK, &enabled)
	if !enabled.Device.Enabled {
		t.Fatal("expected enabled device")
	}

	var renamed struct {
		Device deviceView `json:"device"`
	}
	doJSON(t, handler, http.MethodPatch, "/api/v1/admin/devices/"+created.Device.ID, map[string]string{"alias": "worker-renamed"}, cookie, http.StatusOK, &renamed)
	if renamed.Device.Alias != "worker-renamed" {
		t.Fatalf("expected renamed device alias, got %+v", renamed)
	}
	assertSignedHeartbeat(t, handler, created.Device.ID, created.Secret, http.StatusAccepted)

	var rotated struct {
		Device deviceView `json:"device"`
		Secret string     `json:"secret"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/devices/"+created.Device.ID+"/rotate-secret", nil, cookie, http.StatusOK, &rotated)
	if rotated.Secret == "" || rotated.Secret == created.Secret {
		t.Fatal("expected a new rotated secret")
	}
	assertSignedHeartbeat(t, handler, created.Device.ID, created.Secret, http.StatusUnauthorized)
	assertSignedHeartbeat(t, handler, created.Device.ID, rotated.Secret, http.StatusAccepted)

	sampleAt := time.Now().UTC()
	util := 55.0
	if err := app.metrics.AppendBatch(model.SampleBatch{
		DeviceID:     created.Device.ID,
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{{
			Timestamp: sampleAt,
			GPUs: []model.GPUStatus{{
				GPUID:                 "0",
				UUIDHash:              "sensitive-uuid",
				Name:                  "NVIDIA Test GPU",
				DriverVersion:         "999.1",
				MemoryTotalBytes:      16 * 1024 * 1024 * 1024,
				MemoryUsedBytes:       4 * 1024 * 1024 * 1024,
				UtilizationGPUPercent: &util,
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.processes.Replace(model.ProcessBatch{
		DeviceID:  created.Device.ID,
		Timestamp: sampleAt,
		Processes: []model.ProcessSnapshot{{
			GPUID:           "0",
			PID:             1234,
			ProcessName:     "test.exe",
			UsedMemoryBytes: 1024,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	var beforeDelete overviewResponse
	doJSON(t, handler, http.MethodGet, "/api/v1/overview", nil, cookie, http.StatusOK, &beforeDelete)
	if beforeDelete.GPUCount != 1 || len(beforeDelete.LatestProcesses) != 1 || beforeDelete.DatabaseSizeBytes == 0 {
		t.Fatalf("expected created device snapshots before delete, got %+v", beforeDelete)
	}
	doJSON(t, handler, http.MethodGet, "/api/v1/guest/overview", nil, nil, http.StatusForbidden, nil)
	var guestConfig struct {
		OK      bool          `json:"ok"`
		Service serviceStatus `json:"service"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/guest", map[string]bool{"enabled": true}, cookie, http.StatusOK, &guestConfig)
	if !guestConfig.OK || !guestConfig.Service.GuestEnabled {
		t.Fatalf("expected guest access enabled, got %+v", guestConfig)
	}
	var guestOverview overviewResponse
	req := httptest.NewRequest(http.MethodGet, "/api/v1/guest/overview", nil)
	req.Header.Set("X-GPUFleet-Guest-Fingerprint", "fp-test")
	req.Header.Set("X-GPUFleet-Guest-Language", "zh-CN")
	req.Header.Set("X-GPUFleet-Guest-Platform", "test-platform")
	req.Header.Set("X-GPUFleet-Guest-Screen", "1920x1080x24")
	req.Header.Set("X-GPUFleet-Guest-Timezone", "Asia/Shanghai")
	req.RemoteAddr = "203.0.113.9:4567"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected guest overview 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &guestOverview); err != nil {
		t.Fatal(err)
	}
	if !guestOverview.Guest || len(guestOverview.LatestProcesses) != 0 || guestOverview.LatestGPUs[0].DeviceID == created.Device.ID || guestOverview.LatestGPUs[0].GPU.UUIDHash != "" || guestOverview.LatestGPUs[0].GPU.DriverVersion != "" {
		t.Fatalf("guest overview leaked sensitive data: %+v", guestOverview)
	}
	var guestSeries []SeriesPoint
	guestSeriesPath := "/api/v1/guest/gpus/0/series?device_id=" + url.QueryEscape(guestOverview.LatestGPUs[0].DeviceID) + "&hours=2"
	req = httptest.NewRequest(http.MethodGet, guestSeriesPath, nil)
	req.Header.Set("X-GPUFleet-Guest-Fingerprint", "fp-test")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected guest GPU series 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &guestSeries); err != nil {
		t.Fatal(err)
	}
	if len(guestSeries) == 0 {
		t.Fatalf("expected guest GPU series points, got none")
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/guest", map[string]bool{"enabled": false}, cookie, http.StatusOK, nil)
	doJSON(t, handler, http.MethodGet, "/api/v1/guest/overview", nil, nil, http.StatusForbidden, nil)
	doJSON(t, handler, http.MethodGet, guestSeriesPath, nil, nil, http.StatusForbidden, nil)
	var guestVisits struct {
		OK     bool         `json:"ok"`
		Visits []GuestVisit `json:"visits"`
	}
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/guest/visits", nil, cookie, http.StatusOK, &guestVisits)
	if !guestVisits.OK || len(guestVisits.Visits) == 0 || guestVisits.Visits[0].Fingerprint != "fp-test" || guestVisits.Visits[0].Platform != "test-platform" {
		t.Fatalf("expected guest fingerprint visit, got %+v", guestVisits)
	}

	var deleted struct {
		Device deviceView `json:"device"`
	}
	doJSON(t, handler, http.MethodDelete, "/api/v1/admin/devices/"+created.Device.ID, nil, cookie, http.StatusOK, &deleted)
	if deleted.Device.ID != created.Device.ID {
		t.Fatalf("unexpected deleted device response: %+v", deleted)
	}
	assertSignedHeartbeat(t, handler, created.Device.ID, rotated.Secret, http.StatusUnauthorized)
	var afterDelete overviewResponse
	doJSON(t, handler, http.MethodGet, "/api/v1/overview", nil, cookie, http.StatusOK, &afterDelete)
	if afterDelete.DeviceCount != 1 || afterDelete.GPUCount != 0 || len(afterDelete.LatestProcesses) != 0 {
		t.Fatalf("expected deleted device to be removed from overview, got %+v", afterDelete)
	}
}

func TestEnergySummaryAPIIntegratesPowerAndDiagnostics(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	type configResponseBody struct {
		Service serviceStatus `json:"service"`
	}
	var configResponse configResponseBody
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{
		"energy_price_per_kwh":     0.75,
		"energy_currency":          "usd",
		"thermal_hot_celsius":      85,
		"idle_utilization_percent": 5,
		"idle_power_watts":         100,
	}, cookie, http.StatusOK, &configResponse)
	if configResponse.Service.Energy.EnergyCurrency != "USD" || configResponse.Service.Energy.EnergyPricePerKWh != 0.75 {
		t.Fatalf("expected energy display settings to be saved, got %+v", configResponse.Service.Energy)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{
		"energy_price_per_kwh": -1,
	}, cookie, http.StatusBadRequest, nil)

	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Minute)
	utilBusy := 40.0
	utilIdle := 2.0
	tempNormal := 72.0
	tempHot := 91.0
	powerBusy := 100.0
	powerIdle := 200.0
	samples := make([]model.GPUSample, 0, 3)
	for index := 0; index < 3; index++ {
		throttle := "0x0000000000000000"
		if index == 2 {
			throttle = "HW Slowdown"
		}
		samples = append(samples, model.GPUSample{
			Timestamp: base.Add(time.Duration(index*15) * time.Minute),
			GPUs: []model.GPUStatus{
				{
					GPUID:                 "0",
					UUIDHash:              "uuid-energy-0",
					Name:                  "NVIDIA Busy GPU",
					DriverVersion:         "999.1",
					MemoryTotalBytes:      16 * 1024 * 1024 * 1024,
					MemoryUsedBytes:       5 * 1024 * 1024 * 1024,
					UtilizationGPUPercent: &utilBusy,
					TemperatureCelsius:    &tempNormal,
					PowerDrawWatts:        &powerBusy,
				},
				{
					GPUID:                 "1",
					UUIDHash:              "uuid-energy-1",
					Name:                  "NVIDIA Idle Hot GPU",
					DriverVersion:         "999.1",
					MemoryTotalBytes:      16 * 1024 * 1024 * 1024,
					MemoryUsedBytes:       1 * 1024 * 1024 * 1024,
					UtilizationGPUPercent: &utilIdle,
					TemperatureCelsius:    &tempHot,
					PowerDrawWatts:        &powerIdle,
					ClockThrottleReasons:  throttle,
				},
			},
		})
	}
	if err := app.metrics.AppendBatch(model.SampleBatch{
		DeviceID:     "local-dev",
		AgentVersion: model.AgentVersion,
		Samples:      samples,
	}); err != nil {
		t.Fatal(err)
	}

	var response energySummaryResponse
	doJSON(t, handler, http.MethodGet, "/api/v1/energy/summary?hours=2", nil, cookie, http.StatusOK, &response)
	assertFloatNear(t, response.Summary.CurrentPowerWatts, 300, 0.001)
	assertFloatNear(t, response.Summary.PeakPowerWatts, 300, 0.001)
	assertFloatNear(t, response.Summary.EnergyKWh, 0.15, 0.0001)
	assertFloatNear(t, response.Summary.EstimatedCost, 0.1125, 0.0001)
	assertFloatNear(t, response.Summary.IdleWasteKWh, 0.1, 0.0001)
	if response.Summary.HotGPUCount != 1 || response.Summary.ThrottledGPUCount != 1 || response.Summary.HighIdlePowerGPUCount != 1 {
		t.Fatalf("unexpected energy summary health counters: %+v", response.Summary)
	}
	if len(response.GPUs) != 2 || response.GPUs[0].GPUID != "1" || !response.GPUs[0].Throttled {
		t.Fatalf("expected energy GPU rows sorted by kWh with throttled hot GPU first, got %+v", response.GPUs)
	}
	kinds := map[string]bool{}
	for _, item := range response.Diagnostics {
		kinds[item.Kind] = true
	}
	for _, want := range []string{"thermal", "throttle", "idle_waste"} {
		if !kinds[want] {
			t.Fatalf("expected diagnostic kind %q, got %+v", want, response.Diagnostics)
		}
	}
	if len(response.Series) != 3 {
		t.Fatalf("expected three energy series buckets, got %+v", response.Series)
	}
}

func TestEnergySummarySkipsOfflinePowerGaps(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	util := 50.0
	tempValue := 65.0
	power := 250.0
	if err := app.metrics.AppendBatch(model.SampleBatch{
		DeviceID:     "local-dev",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{
			{
				Timestamp: base,
				GPUs: []model.GPUStatus{{
					GPUID:                 "0",
					Name:                  "NVIDIA Gap GPU",
					UtilizationGPUPercent: &util,
					TemperatureCelsius:    &tempValue,
					PowerDrawWatts:        &power,
				}},
			},
			{
				Timestamp: base.Add(2 * time.Hour),
				GPUs: []model.GPUStatus{{
					GPUID:                 "0",
					Name:                  "NVIDIA Gap GPU",
					UtilizationGPUPercent: &util,
					TemperatureCelsius:    &tempValue,
					PowerDrawWatts:        &power,
				}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var response energySummaryResponse
	doJSON(t, handler, http.MethodGet, "/api/v1/energy/summary?hours=24", nil, cookie, http.StatusOK, &response)
	if response.Summary.EnergyKWh != 0 || response.GPUs[0].EnergyKWh != 0 {
		t.Fatalf("offline gap should not accumulate energy, got summary=%+v gpus=%+v", response.Summary, response.GPUs)
	}
	if response.Summary.SampleCount != 2 || response.Summary.PowerSampleCount != 2 {
		t.Fatalf("expected samples to remain visible even when gap is skipped, got %+v", response.Summary)
	}
}

func TestEnergySeriesForGPUUsesThirtyDayRollup(t *testing.T) {
	root := t.TempDir()
	store, err := NewMetricsStore(filepath.Join(root, "metrics"), 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	util := 61.0
	power := 244.0
	sampleAt := time.Now().UTC().Add(-hourRollupAge + 2*time.Minute)
	if err := store.AppendBatch(model.SampleBatch{
		DeviceID:     "rig-energy-rollup",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{{
			Timestamp: sampleAt,
			GPUs: []model.GPUStatus{{
				GPUID:                 "0",
				Name:                  "NVIDIA Rollup GPU",
				UtilizationGPUPercent: &util,
				PowerDrawWatts:        &power,
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	segmentPath := filepath.Join(root, "metrics", "samples-"+sampleAt.Format("2006010215")+".jsonl.gz")
	if err := os.Remove(segmentPath); err != nil {
		t.Fatal(err)
	}

	points, err := energySeriesForGPU(store, "rig-energy-rollup", "0", time.Now().UTC().Add(-hourRollupAge), 720)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || points[0].PowerDrawWatts == nil || *points[0].PowerDrawWatts != power {
		t.Fatalf("expected energy API helper to use 30-day rollup index, got %+v", points)
	}
}

func TestEnergySeriesBucketUsesLatestPointOnce(t *testing.T) {
	settings := ServiceConfig{}.EnergySettings()
	base := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	firstPower := 100.0
	latestPower := 220.0
	otherPower := 180.0
	buckets := map[int64]*energySeriesBucket{}

	addEnergySeriesBuckets(buckets, []SeriesPoint{
		{Timestamp: base.Add(2 * time.Minute), PowerDrawWatts: &firstPower},
		{Timestamp: base.Add(12 * time.Minute), PowerDrawWatts: &latestPower},
	}, settings, 168)
	addEnergySeriesBuckets(buckets, []SeriesPoint{
		{Timestamp: base.Add(8 * time.Minute), PowerDrawWatts: &otherPower},
	}, settings, 168)

	series := finishEnergySeries(buckets, 168)
	if len(series) != 1 {
		t.Fatalf("expected one 15-minute energy bucket, got %+v", series)
	}
	if series[0].PowerWatts != latestPower+otherPower || series[0].GPUSampleCount != 2 {
		t.Fatalf("expected latest same-GPU point to replace earlier bucket value, got %+v", series[0])
	}
}

func TestEnergySeriesTrimsSparseLongRangeEdges(t *testing.T) {
	base := time.Date(2026, 6, 9, 8, 0, 0, 0, time.UTC)
	buckets := map[int64]*energySeriesBucket{
		base.Unix():                    &energySeriesBucket{timestamp: base, powerWatts: 100, sampleCount: 1},
		base.Add(time.Hour).Unix():     &energySeriesBucket{timestamp: base.Add(time.Hour), powerWatts: 400, sampleCount: 4},
		base.Add(2 * time.Hour).Unix(): &energySeriesBucket{timestamp: base.Add(2 * time.Hour), powerWatts: 410, sampleCount: 4},
		base.Add(3 * time.Hour).Unix(): &energySeriesBucket{timestamp: base.Add(3 * time.Hour), powerWatts: 110, sampleCount: 1},
	}

	series := finishEnergySeries(buckets, 168)
	if len(series) != 2 || !series[0].Timestamp.Equal(base.Add(time.Hour)) || !series[1].Timestamp.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("expected sparse long-range edge buckets to be trimmed, got %+v", series)
	}
}

func TestTinyIdleWasteDoesNotCreateEnergyDiagnostic(t *testing.T) {
	settings := ServiceConfig{}.EnergySettings()
	lowWaste := minDisplayIdleWasteKWh - 0.0001
	visibleWaste := minDisplayIdleWasteKWh

	if hasDisplayableIdleWasteKWh(lowWaste) {
		t.Fatalf("expected low idle waste %.4f kWh to be hidden", lowWaste)
	}
	if diagnostics := diagnosticsForEnergyGPU(energyGPUStat{IdleWasteKWh: lowWaste}, settings); len(diagnostics) != 0 {
		t.Fatalf("expected low idle waste diagnostic to be filtered, got %+v", diagnostics)
	}
	if !hasDisplayableIdleWasteKWh(visibleWaste) {
		t.Fatalf("expected %.4f kWh to be displayable", visibleWaste)
	}
	if diagnostics := diagnosticsForEnergyGPU(energyGPUStat{IdleWasteKWh: visibleWaste}, settings); len(diagnostics) != 1 || diagnostics[0].Kind != "idle_waste" {
		t.Fatalf("expected displayable idle waste diagnostic, got %+v", diagnostics)
	}
}

func TestLegacyAgentSignatureAcceptedOnlyForKnownOldAgent(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	device, secret, err := app.meta.CreateDevice("legacy-agent")
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/agent/heartbeat"
	at := time.Now().UTC().Truncate(time.Second)
	heartbeat := model.Heartbeat{
		AgentVersion: "0.1.0",
		Hostname:     "legacy-host",
		OS:           "linux",
		GPUCount:     1,
		Timestamp:    at,
	}
	body, err := json.Marshal(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	legacyStatus := func(nonce string) int {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set(auth.HeaderDeviceID, device.ID)
		req.Header.Set(auth.HeaderTimestamp, at.Format(time.RFC3339))
		req.Header.Set(auth.HeaderNonce, nonce)
		req.Header.Set(auth.HeaderSignature, auth.LegacySign(http.MethodPost, path, body, secret, at, nonce))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	if status := legacyStatus("legacy-signature-without-known-version"); status != http.StatusUnauthorized {
		t.Fatalf("expected legacy signature to be rejected before the device is known old, got %d", status)
	}
	if err := app.meta.UpdateHeartbeat(device.ID, func(device *Device) {
		device.AgentVersion = "0.1.0"
	}); err != nil {
		t.Fatal(err)
	}
	if status := legacyStatus("legacy-signature-for-old-agent-default-off"); status != http.StatusUnauthorized {
		t.Fatalf("expected legacy signature to be rejected while compatibility is disabled, got %d", status)
	}

	cookie := loginCookie(t, handler)
	var enabledResponse struct {
		Service serviceStatus `json:"service"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]bool{"legacy_agent_auth_enabled": true}, cookie, http.StatusOK, &enabledResponse)
	if !enabledResponse.Service.LegacyAgentAuth {
		t.Fatalf("expected legacy Agent compatibility to be enabled, got %+v", enabledResponse.Service)
	}
	assertAuditType(t, app, "legacy_agent_auth_enabled")
	if status := legacyStatus("legacy-signature-for-old-agent-enabled"); status != http.StatusAccepted {
		t.Fatalf("expected legacy signature to be accepted for known old agent after enabling compatibility, got %d", status)
	}
	assertAuditType(t, app, "device_auth_legacy_signature")
	var disabledResponse struct {
		Service serviceStatus `json:"service"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]bool{"legacy_agent_auth_enabled": false}, cookie, http.StatusOK, &disabledResponse)
	if disabledResponse.Service.LegacyAgentAuth {
		t.Fatalf("expected legacy Agent compatibility to be disabled, got %+v", disabledResponse.Service)
	}
	assertAuditType(t, app, "legacy_agent_auth_disabled")
	if status := legacyStatus("legacy-signature-for-old-agent-disabled"); status != http.StatusUnauthorized {
		t.Fatalf("expected legacy signature to be rejected after disabling compatibility, got %d", status)
	}

	if err := app.meta.UpdateHeartbeat(device.ID, func(device *Device) {
		device.AgentVersion = version.Version
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.meta.UpdateLegacyAgentAuthEnabled(true); err != nil {
		t.Fatal(err)
	}
	if status := legacyStatus("legacy-signature-for-current-agent"); status != http.StatusUnauthorized {
		t.Fatalf("expected legacy signature to be rejected for current agent, got %d", status)
	}
}

func TestAgentConfigReportStoredAndAudited(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	device, secret, err := app.meta.CreateDevice("config-agent")
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/agent/config"
	report := model.AgentConfigReport{
		AgentVersion:     model.AgentVersion,
		CollectedAt:      time.Now().UTC(),
		Hostname:         "config-host",
		OS:               "linux",
		Architecture:     "amd64",
		Runtime:          "go-test",
		ServerURL:        "https://agent:secret@example.com:9008",
		NvidiaSMIVersion: strings.Repeat("v", 2200),
		QueuePath:        "/var/lib/gpufleet-agent/queue",
		GPUs: []model.AgentGPUConfig{{
			GPUID:            "gpu0",
			Name:             "Tesla V100",
			UUIDHash:         "sha256:test",
			DriverVersion:    "550.01",
			MemoryTotalBytes: 16 * 1024 * 1024 * 1024,
		}},
		CollectionErrors: []string{strings.Repeat("e", 300)},
	}
	body, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if err := auth.AttachSignedHeaders(req, body, device.ID, secret, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected config report accepted, got %d with body %q", rec.Code, rec.Body.String())
	}
	var stored *model.AgentConfigReport
	for _, item := range app.meta.ListDevices() {
		if item.ID == device.ID {
			stored = item.ConfigReport
			break
		}
	}
	if stored == nil {
		t.Fatal("expected config report to be stored on device metadata")
	}
	if stored.DeviceID != device.ID || stored.Hostname != "config-host" || len(stored.GPUs) != 1 {
		t.Fatalf("unexpected stored config report: %+v", stored)
	}
	if strings.Contains(stored.ServerURL, "secret") || !strings.Contains(stored.ServerURL, "redacted") {
		t.Fatalf("expected server URL credentials to be redacted, got %q", stored.ServerURL)
	}
	if len(stored.NvidiaSMIVersion) != 2003 || !strings.HasSuffix(stored.NvidiaSMIVersion, "...") {
		t.Fatalf("expected nvidia-smi version to be limited, got %d", len(stored.NvidiaSMIVersion))
	}
	if len(stored.CollectionErrors[0]) != 243 || !strings.HasSuffix(stored.CollectionErrors[0], "...") {
		t.Fatalf("expected collection error to be limited, got %d", len(stored.CollectionErrors[0]))
	}
	assertAuditType(t, app, "device_config_reported")
}

func TestAgentUpdatePolicyAndEvents(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	app.config.AgentUpdateManifestURL = "https://defaults.example.com/gpufleet-agent.json"
	app.config.AgentUpdatePublicKey = "default-public-key"
	handler := app.Handler()
	cookie := loginCookie(t, handler)
	if _, err := app.meta.SetDeviceEnabled("local-dev", false); err != nil {
		t.Fatal(err)
	}

	policy := model.AgentUpdatePolicy{
		Enabled:              true,
		Mode:                 "patch",
		DesiredVersion:       "0.1.10",
		ManifestURL:          "https://updates.example.com/gpufleet-agent.json",
		PublicKey:            "base64-public-key",
		CheckIntervalSeconds: 600,
		Rollout:              "all",
		MaxParallel:          2,
	}
	type configResponseBody struct {
		Service serviceStatus `json:"service"`
	}
	var configResponse configResponseBody
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{"agent_update": policy}, cookie, http.StatusOK, &configResponse)
	if !configResponse.Service.AgentUpdate.Enabled || configResponse.Service.AgentUpdate.DesiredVersion != "0.1.10" {
		t.Fatalf("unexpected agent update policy in service status: %+v", configResponse.Service.AgentUpdate)
	}
	assertAuditType(t, app, "agent_update_policy_enabled")

	configResponse = configResponseBody{}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{"agent_update": model.AgentUpdatePolicy{
		Enabled:              true,
		Mode:                 "patch",
		ManifestURL:          "https://updates.example.com/gpufleet-agent.json",
		PublicKey:            "base64-public-key",
		CheckIntervalSeconds: 600,
		Rollout:              "all",
		MaxParallel:          1,
	}}, cookie, http.StatusOK, &configResponse)
	if !configResponse.Service.AgentUpdate.Enabled || configResponse.Service.AgentUpdate.DesiredVersion != "" {
		t.Fatalf("expected blank desired version to mean latest allowed patch, got %+v", configResponse.Service.AgentUpdate)
	}

	configResponse = configResponseBody{}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{"agent_update": model.AgentUpdatePolicy{
		Enabled:              true,
		Mode:                 "patch",
		CheckIntervalSeconds: 600,
		Rollout:              "canary",
		MaxParallel:          1,
	}}, cookie, http.StatusOK, &configResponse)
	if configResponse.Service.AgentUpdate.ManifestURL != policy.ManifestURL || configResponse.Service.AgentUpdate.PublicKey != policy.PublicKey {
		t.Fatalf("expected existing Agent update source to be reused, got %+v", configResponse.Service.AgentUpdate)
	}

	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{"agent_update": model.AgentUpdatePolicy{
		Enabled:        true,
		Mode:           "patch",
		DesiredVersion: "0.1.10",
		ManifestURL:    "https://user:secret@updates.example.com/manifest.json",
		PublicKey:      "base64-public-key",
	}}, cookie, http.StatusBadRequest, nil)

	canaryPolicy := model.AgentUpdatePolicy{
		Enabled:              true,
		Mode:                 "patch",
		ManifestURL:          policy.ManifestURL,
		PublicKey:            policy.PublicKey,
		CheckIntervalSeconds: 600,
		Rollout:              "canary",
		MaxParallel:          1,
	}
	configResponse = configResponseBody{}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{"agent_update": canaryPolicy}, cookie, http.StatusOK, &configResponse)
	if configResponse.Service.AgentUpdate.DesiredVersion != "" || configResponse.Service.AgentUpdate.Rollout != "canary" {
		t.Fatalf("expected blank-target canary policy, got %+v", configResponse.Service.AgentUpdate)
	}

	device, secret, err := app.meta.CreateDevice("updating-agent")
	if err != nil {
		t.Fatal(err)
	}
	second, secondSecret, err := app.meta.CreateDevice("zzz-updating-agent")
	if err != nil {
		t.Fatal(err)
	}
	policyBody := []byte(`{"agent_version":"` + model.AgentVersion + `"}`)
	policyReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/update-policy", bytes.NewReader(policyBody))
	if err := auth.AttachSignedHeaders(policyReq, policyBody, device.ID, secret, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	policyRec := httptest.NewRecorder()
	handler.ServeHTTP(policyRec, policyReq)
	if policyRec.Code != http.StatusOK {
		t.Fatalf("expected policy request ok, got %d with body %q", policyRec.Code, policyRec.Body.String())
	}
	var policyResult struct {
		Policy model.AgentUpdatePolicy `json:"policy"`
	}
	if err := json.Unmarshal(policyRec.Body.Bytes(), &policyResult); err != nil {
		t.Fatal(err)
	}
	if !policyResult.Policy.Enabled || policyResult.Policy.ManifestURL != canaryPolicy.ManifestURL || policyResult.Policy.DesiredVersion != "" {
		t.Fatalf("unexpected policy response: %+v", policyResult.Policy)
	}
	secondPolicyReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/update-policy", bytes.NewReader(policyBody))
	if err := auth.AttachSignedHeaders(secondPolicyReq, policyBody, second.ID, secondSecret, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	secondPolicyRec := httptest.NewRecorder()
	handler.ServeHTTP(secondPolicyRec, secondPolicyReq)
	if secondPolicyRec.Code != http.StatusOK {
		t.Fatalf("expected second policy request ok, got %d with body %q", secondPolicyRec.Code, secondPolicyRec.Body.String())
	}
	var secondPolicyResult struct {
		Policy model.AgentUpdatePolicy `json:"policy"`
	}
	if err := json.Unmarshal(secondPolicyRec.Body.Bytes(), &secondPolicyResult); err != nil {
		t.Fatal(err)
	}
	if secondPolicyResult.Policy.Enabled {
		t.Fatalf("expected second canary Agent to wait while first is active, got %+v", secondPolicyResult.Policy)
	}

	event := model.AgentUpdateEvent{
		Status:         "applied",
		CurrentVersion: model.AgentVersion,
		TargetVersion:  "0.1.10",
		ManifestURL:    canaryPolicy.ManifestURL,
		ArtifactSHA256: strings.Repeat("a", 64),
		Message:        "downloaded and verified",
	}
	eventBody, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	eventReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/update-events", bytes.NewReader(eventBody))
	if err := auth.AttachSignedHeaders(eventReq, eventBody, device.ID, secret, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	eventRec := httptest.NewRecorder()
	handler.ServeHTTP(eventRec, eventReq)
	if eventRec.Code != http.StatusAccepted {
		t.Fatalf("expected update event accepted, got %d with body %q", eventRec.Code, eventRec.Body.String())
	}
	var stored *model.AgentUpdateState
	for _, item := range app.meta.ListDevices() {
		if item.ID == device.ID {
			stored = item.UpdateState
			break
		}
	}
	if stored == nil || stored.Status != "applied" || stored.TargetVersion != "0.1.10" {
		t.Fatalf("expected update state to be stored, got %+v", stored)
	}
	assertAuditType(t, app, "agent_update_event")

	policyReq = httptest.NewRequest(http.MethodPost, "/api/v1/agent/update-policy", bytes.NewReader(policyBody))
	if err := auth.AttachSignedHeaders(policyReq, policyBody, device.ID, secret, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	policyRec = httptest.NewRecorder()
	handler.ServeHTTP(policyRec, policyReq)
	if policyRec.Code != http.StatusOK {
		t.Fatalf("expected scout policy request after canary success ok, got %d with body %q", policyRec.Code, policyRec.Body.String())
	}
	if err := json.Unmarshal(policyRec.Body.Bytes(), &policyResult); err != nil {
		t.Fatal(err)
	}
	if !policyResult.Policy.Enabled {
		t.Fatalf("expected first blank-target canary Agent to remain a scout for later patch releases, got %+v", policyResult.Policy)
	}

	secondPolicyReq = httptest.NewRequest(http.MethodPost, "/api/v1/agent/update-policy", bytes.NewReader(policyBody))
	if err := auth.AttachSignedHeaders(secondPolicyReq, policyBody, second.ID, secondSecret, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	secondPolicyRec = httptest.NewRecorder()
	handler.ServeHTTP(secondPolicyRec, secondPolicyReq)
	if secondPolicyRec.Code != http.StatusOK {
		t.Fatalf("expected second policy request after canary success ok, got %d with body %q", secondPolicyRec.Code, secondPolicyRec.Body.String())
	}
	if err := json.Unmarshal(secondPolicyRec.Body.Bytes(), &secondPolicyResult); err != nil {
		t.Fatal(err)
	}
	if !secondPolicyResult.Policy.Enabled {
		t.Fatalf("expected second canary Agent to proceed after first applied update, got %+v", secondPolicyResult.Policy)
	}
}

func TestAgentUpdatePolicyUsesConfiguredDefaultSource(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	app.config.AgentUpdateManifestURL = "https://defaults.example.com/gpufleet-agent.json"
	app.config.AgentUpdatePublicKey = "default-public-key"
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var configResponse struct {
		Service serviceStatus `json:"service"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{"agent_update": model.AgentUpdatePolicy{
		Enabled:              true,
		Mode:                 "patch",
		CheckIntervalSeconds: 600,
		Rollout:              "canary",
		MaxParallel:          1,
	}}, cookie, http.StatusOK, &configResponse)
	if configResponse.Service.AgentUpdate.ManifestURL != app.config.AgentUpdateManifestURL || configResponse.Service.AgentUpdate.PublicKey != app.config.AgentUpdatePublicKey {
		t.Fatalf("expected configured default Agent update source to be applied, got %+v", configResponse.Service.AgentUpdate)
	}
}

func TestAgentUpdatePolicyUsesOfficialGitHubSourceByDefault(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var configResponse struct {
		Service serviceStatus `json:"service"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]any{"agent_update": model.AgentUpdatePolicy{
		Enabled:              true,
		Mode:                 "patch",
		CheckIntervalSeconds: 600,
		Rollout:              "canary",
		MaxParallel:          1,
	}}, cookie, http.StatusOK, &configResponse)
	policy := configResponse.Service.AgentUpdate
	if policy.Source != version.OfficialAgentUpdateSource {
		t.Fatalf("expected official GitHub source, got %+v", policy)
	}
	if policy.ManifestURL != version.OfficialAgentUpdateManifestURL || policy.PublicKey != version.OfficialAgentUpdatePublicKey {
		t.Fatalf("expected official Agent update source to be applied, got %+v", policy)
	}
}

func TestAgentUpdatePolicyInfersCustomSourceForLegacyPolicy(t *testing.T) {
	policy := sanitizeAgentUpdatePolicy(model.AgentUpdatePolicy{
		Enabled:     true,
		ManifestURL: "https://updates.example.com/gpufleet-agent.json",
		PublicKey:   "base64-public-key",
	})
	if policy.Source != version.CustomAgentUpdateSource {
		t.Fatalf("expected legacy custom policy source to be inferred, got %+v", policy)
	}
}

func TestInvalidAgentSignatureDoesNotConsumeNonce(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var created struct {
		Device deviceView `json:"device"`
		Secret string     `json:"secret"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/devices", map[string]string{"alias": "worker"}, cookie, http.StatusCreated, &created)

	heartbeat := model.Heartbeat{
		AgentVersion: model.AgentVersion,
		Hostname:     "test-host",
		OS:           "linux",
		GPUCount:     1,
		Timestamp:    time.Now().UTC(),
	}
	body, err := json.Marshal(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	nonce := "nonce-reused-after-bad-signature"
	path := "/api/v1/agent/heartbeat"
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.HeaderDeviceID, created.Device.ID)
	req.Header.Set(auth.HeaderTimestamp, at.Format(time.RFC3339))
	req.Header.Set(auth.HeaderNonce, nonce)
	req.Header.Set(auth.HeaderSignature, "bad-signature")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected bad signature to be unauthorized, got %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.HeaderDeviceID, created.Device.ID)
	req.Header.Set(auth.HeaderTimestamp, at.Format(time.RFC3339))
	req.Header.Set(auth.HeaderNonce, nonce)
	req.Header.Set(auth.HeaderSignature, auth.Sign(http.MethodPost, path, body, created.Device.ID, created.Secret, at, nonce))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected valid retry with same nonce to succeed, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestLoginRateLimitShortWindow(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	app.loginGuard = NewLoginGuard(100, 30*time.Minute, 5*time.Minute, time.Hour)
	handler := app.Handler()

	for i := 0; i < 10; i++ {
		doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "wrong"}, nil, http.StatusUnauthorized, nil)
	}
	rec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "wrong"}, nil, http.StatusTooManyRequests, nil)
	assertRetryAfter(t, rec)
}

func TestLoginBruteForceLockout(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	app.loginRate = NewRateLimiter(100, time.Minute)
	handler := app.Handler()

	for i := 0; i < 4; i++ {
		doJSONFrom(t, handler, "203.0.113.10:39000", http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "wrong"}, nil, http.StatusUnauthorized, nil)
	}
	rec := doJSONFrom(t, handler, "203.0.113.10:39000", http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "wrong"}, nil, http.StatusTooManyRequests, nil)
	assertRetryAfter(t, rec)

	doJSONFrom(t, handler, "203.0.113.10:39000", http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "admin-test"}, nil, http.StatusTooManyRequests, nil)
	doJSONFrom(t, handler, "203.0.113.11:39000", http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "admin-test"}, nil, http.StatusOK, nil)
}

func TestLoginSuccessClearsFailureState(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	app.loginRate = NewRateLimiter(100, time.Minute)
	handler := app.Handler()

	for i := 0; i < 4; i++ {
		doJSONFrom(t, handler, "203.0.113.12:39000", http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "wrong"}, nil, http.StatusUnauthorized, nil)
	}
	doJSONFrom(t, handler, "203.0.113.12:39000", http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "admin-test"}, nil, http.StatusOK, nil)
	for i := 0; i < 4; i++ {
		doJSONFrom(t, handler, "203.0.113.12:39000", http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "wrong"}, nil, http.StatusUnauthorized, nil)
	}
}

func TestPasswordHashUsesPBKDF2AndMigratesLegacyHashes(t *testing.T) {
	account, err := NewAdminAccount("admin", "admin-test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(account.PasswordHash, passwordHashPBKDF2Prefix+"$") {
		t.Fatalf("expected PBKDF2 password hash, got %q", account.PasswordHash)
	}
	if ok, upgrade := verifyPassword("admin-test", account); !ok || upgrade {
		t.Fatalf("expected PBKDF2 password to verify without upgrade, ok=%v upgrade=%v", ok, upgrade)
	}

	root := t.TempDir()
	store := &MetadataStore{
		path: filepath.Join(root, "metadata.json"),
		data: metadataFile{
			CreatedAt: time.Now().UTC(),
			Admin: AdminAccount{
				Username:     "admin",
				Salt:         "legacy-salt",
				Iterations:   120000,
				PasswordHash: deriveLegacyPassword("admin-test", "legacy-salt", 120000),
			},
			Devices:        map[string]*Device{},
			WebSessions:    map[string]WebSession{},
			LastProcessSet: map[string]time.Time{},
		},
	}
	if !store.VerifyAdmin("admin-test") {
		t.Fatal("expected legacy password hash to verify")
	}
	if !strings.HasPrefix(store.data.Admin.PasswordHash, passwordHashPBKDF2Prefix+"$") {
		t.Fatalf("expected legacy password hash to migrate, got %q", store.data.Admin.PasswordHash)
	}
}

func TestLoginRejectsUsernameField(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()

	doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": "admin",
		"password": "admin-test",
	}, nil, http.StatusBadRequest, nil)
}

func TestLoginSessionRemembersBrowserForThirtyDays(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	rec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "admin-test"}, nil, http.StatusOK, nil)
	cookie := sessionCookie(t, rec)
	if cookie.MaxAge != int(webSessionTTL.Seconds()) {
		t.Fatalf("expected 30 day session max age, got %d", cookie.MaxAge)
	}
	if time.Until(cookie.Expires) < 29*24*time.Hour {
		t.Fatalf("expected session cookie to expire in about 30 days, got %s", cookie.Expires)
	}

	restarted := newTestApp(t, root, filepath.Join(root, "missing-web"))
	restartedHandler := restarted.Handler()
	responseBodyWithCookie(t, restartedHandler, "/api/v1/overview", cookie, http.StatusOK)
}

func TestLoginCookieUsesForwardedProtoForSecureFlag(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()

	rec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "admin-test"}, nil, http.StatusOK, nil)
	if cookie := sessionCookie(t, rec); cookie.Secure {
		t.Fatal("plain HTTP login should not set Secure cookie")
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"password":"admin-test"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected forwarded HTTPS login to succeed, got %d: %s", rec.Code, rec.Body.String())
	}
	if cookie := sessionCookie(t, rec); !cookie.Secure {
		t.Fatal("forwarded HTTPS login should set Secure cookie")
	}
}

func TestInitialSetupCreatesPasswordCredential(t *testing.T) {
	root := t.TempDir()
	app, generated, err := NewApp(Config{
		Addr:                 "127.0.0.1:8088",
		AddrExplicit:         true,
		DataDir:              filepath.Join(root, "data"),
		WebDir:               filepath.Join(root, "missing-web"),
		MinFreeBytes:         1,
		Retention:            time.Hour,
		DisableUpdateMonitor: true,
		DisableTelemetry:     true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if generated != "" {
		t.Fatalf("first setup should not generate a hidden admin password, got %q", generated)
	}
	handler := app.Handler()

	var status setupStatusResponse
	doJSON(t, handler, http.MethodGet, "/api/v1/setup/status", nil, nil, http.StatusOK, &status)
	if !status.SetupRequired || status.SetupComplete {
		t.Fatalf("expected setup to be required, got %+v", status)
	}
	if status.Service.Language != defaultLanguage {
		t.Fatalf("expected default language %q, got %q", defaultLanguage, status.Service.Language)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "setup-pass"}, nil, http.StatusUnauthorized, nil)

	var applied struct {
		OK              bool          `json:"ok"`
		Service         serviceStatus `json:"service"`
		RestartRequired bool          `json:"restart_required"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/setup/apply", map[string]any{
		"password": "setup-pass",
		"port":     9091,
		"language": "en-US",
	}, nil, http.StatusOK, &applied)
	if !applied.OK || applied.Service.ConfiguredPort != 9091 || applied.Service.Language != "en-US" || !applied.RestartRequired {
		t.Fatalf("unexpected setup apply response: %+v", applied)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/setup/apply", map[string]any{
		"password": "another-pass",
		"port":     9092,
	}, nil, http.StatusForbidden, nil)
	rec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "setup-pass"}, nil, http.StatusOK, nil)
	if len(rec.Result().Cookies()) == 0 {
		t.Fatal("expected password-only login to set a session cookie")
	}
}

func TestServerDoesNotCreateBootstrapDeviceByDefault(t *testing.T) {
	root := t.TempDir()
	app, _, err := NewApp(Config{
		Addr:                 "127.0.0.1:8088",
		AddrExplicit:         true,
		DataDir:              filepath.Join(root, "data"),
		WebDir:               filepath.Join(root, "missing-web"),
		MinFreeBytes:         1,
		Retention:            time.Hour,
		AdminPassword:        "admin-test",
		DisableUpdateMonitor: true,
		DisableTelemetry:     true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.Handler()
	var overview overviewResponse
	doJSON(t, handler, http.MethodGet, "/api/v1/overview", nil, loginCookie(t, handler), http.StatusOK, &overview)
	if overview.DeviceCount != 0 || len(overview.Devices) != 0 {
		t.Fatalf("expected no bootstrap device without explicit bootstrap config, got %+v", overview.Devices)
	}
}

func TestAdminRuntimeConfigCertificateAndDownload(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	handler := app.Handler()
	cookie := loginCookie(t, handler)

	var portUpdate struct {
		OK              bool          `json:"ok"`
		Service         serviceStatus `json:"service"`
		RestartRequired bool          `json:"restart_required"`
	}
	var reserveUpdate struct {
		OK              bool          `json:"ok"`
		Service         serviceStatus `json:"service"`
		RestartRequired bool          `json:"restart_required"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]int{"min_free_mb": 101}, cookie, http.StatusOK, &reserveUpdate)
	if !reserveUpdate.OK || reserveUpdate.Service.MinFreeBytes != 101*1024*1024 || reserveUpdate.RestartRequired {
		t.Fatalf("unexpected disk reserve update response: %+v", reserveUpdate)
	}
	var reserveOverview overviewResponse
	doJSON(t, handler, http.MethodGet, "/api/v1/overview", nil, cookie, http.StatusOK, &reserveOverview)
	if reserveOverview.MinFreeSpaceBytes != 101*1024*1024 || reserveOverview.Disk.MinFreeBytes != 101*1024*1024 {
		t.Fatalf("disk reserve should update immediately, got overview=%d disk=%d", reserveOverview.MinFreeSpaceBytes, reserveOverview.Disk.MinFreeBytes)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]int{"min_free_mb": 99}, cookie, http.StatusBadRequest, nil)
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/server-config", map[string]int{"port": 9443}, cookie, http.StatusOK, &portUpdate)
	if !portUpdate.OK || portUpdate.Service.ConfiguredPort != 9443 || !portUpdate.RestartRequired {
		t.Fatalf("unexpected port update response: %+v", portUpdate)
	}

	var languageUpdate struct {
		OK              bool          `json:"ok"`
		Service         serviceStatus `json:"service"`
		RestartRequired bool          `json:"restart_required"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/language", map[string]string{"language": "en-US"}, cookie, http.StatusOK, &languageUpdate)
	if !languageUpdate.OK || languageUpdate.Service.Language != "en-US" {
		t.Fatalf("unexpected language update response: %+v", languageUpdate)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/language", map[string]string{"language": "fr-FR"}, cookie, http.StatusBadRequest, nil)

	var proxyUpdate struct {
		OK              bool          `json:"ok"`
		Service         serviceStatus `json:"service"`
		RestartRequired bool          `json:"restart_required"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/proxy", map[string]string{"proxy_url": "http://proxy-user:local-dev-secret@127.0.0.1:7890"}, cookie, http.StatusOK, &proxyUpdate)
	if !proxyUpdate.OK || proxyUpdate.Service.UpdateProxy != "http://proxy-user:local-dev-secret@127.0.0.1:7890" || proxyUpdate.RestartRequired {
		t.Fatalf("unexpected update proxy response: %+v", proxyUpdate)
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/update/proxy", map[string]string{"proxy_url": "ftp://127.0.0.1:21"}, cookie, http.StatusBadRequest, nil)

	app.updateScheduleRestart = func(req updateRestartRequest) error {
		if req.ReplaceExecutable || req.CurrentExe == "" || req.NextExe != "" || req.PID <= 0 || req.RestartAt.IsZero() {
			t.Fatalf("unexpected certificate restart request: %+v", req)
		}
		return nil
	}
	app.updateExit = func() {}

	certPEM, keyPEM, notAfter := testCertificate(t)
	var certUpdate struct {
		OK              bool          `json:"ok"`
		Service         serviceStatus `json:"service"`
		RestartRequired bool          `json:"restart_required"`
		Restarting      bool          `json:"restarting"`
		RestartAt       time.Time     `json:"restart_at"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/certificate", map[string]string{
		"certificate_pem": string(certPEM),
		"private_key_pem": string(keyPEM),
	}, cookie, http.StatusOK, &certUpdate)
	if !certUpdate.OK || !certUpdate.Service.HTTPSEnabled || certUpdate.Service.CertNotAfter.IsZero() || !certUpdate.RestartRequired || !certUpdate.Restarting || certUpdate.RestartAt.IsZero() {
		t.Fatalf("unexpected certificate update response: %+v", certUpdate)
	}
	if !sameSecond(certUpdate.Service.CertNotAfter, notAfter) {
		t.Fatalf("expected cert expiry %s, got %s", notAfter, certUpdate.Service.CertNotAfter)
	}

	var manualRestart struct {
		OK              bool          `json:"ok"`
		Service         serviceStatus `json:"service"`
		RestartRequired bool          `json:"restart_required"`
		Restarting      bool          `json:"restarting"`
		RestartAt       time.Time     `json:"restart_at"`
	}
	doJSON(t, handler, http.MethodPost, "/api/v1/admin/restart", nil, cookie, http.StatusOK, &manualRestart)
	if !manualRestart.OK || !manualRestart.RestartRequired || !manualRestart.Restarting || manualRestart.RestartAt.IsZero() {
		t.Fatalf("unexpected manual restart response: %+v", manualRestart)
	}
	doJSON(t, handler, http.MethodGet, "/api/v1/admin/restart", nil, cookie, http.StatusMethodNotAllowed, nil)

	doJSON(t, handler, http.MethodPost, "/api/v1/admin/password", map[string]string{
		"current_password": "admin-test",
		"next_password":    "next-pass",
	}, cookie, http.StatusOK, nil)
	doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "admin-test"}, nil, http.StatusUnauthorized, nil)
	doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "next-pass"}, nil, http.StatusOK, nil)

	entries := downloadZipEntries(t, handler, cookie)
	if !entries["metadata.json"] {
		t.Fatalf("expected metadata.json in database download, got %+v", entries)
	}
	for name := range entries {
		if strings.HasPrefix(name, "certs/") {
			t.Fatalf("database download must not include certificate private material, got %s", name)
		}
	}

	if err := app.meta.AddAuditEvent(AuditEvent{
		At:        time.Now().UTC(),
		Type:      "diagnostics_test",
		Message:   "captured remote address",
		RemoteIP:  "203.0.113.42",
		RequestID: "req-test",
	}); err != nil {
		t.Fatal(err)
	}
	app.updateMu.Lock()
	app.updateStatusCache = updateStatus{
		Supported: true,
		Remote:    "https://repo-user:local-dev-secret@example.com/stlin256/GPU-Fleet.git",
		CheckedAt: time.Now().UTC(),
		Message:   "cached update status",
		Detail:    "local-dev-secret",
	}
	app.updateStatusCacheOK = true
	app.updateMu.Unlock()
	now := time.Now().UTC()
	util := 99.0
	temp := 86.0
	power := 245.0
	if err := app.metrics.AppendBatch(model.SampleBatch{
		DeviceID:     "local-dev",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{{
			Timestamp: now,
			GPUs: []model.GPUStatus{{
				GPUID:                 "gpu0",
				UUIDHash:              "uuid-hash-test",
				Name:                  "NVIDIA Diagnostic GPU",
				DriverVersion:         "999.1",
				VBIOSVersion:          "vbios-test",
				MemoryTotalBytes:      16 * 1024 * 1024 * 1024,
				MemoryUsedBytes:       8 * 1024 * 1024 * 1024,
				UtilizationGPUPercent: &util,
				TemperatureCelsius:    &temp,
				PowerDrawWatts:        &power,
				PCIeLinkGeneration:    "3",
				PCIeLinkGenerationMax: "4",
				PCIeLinkWidth:         "8",
				PCIeLinkWidthMax:      "16",
				ClockThrottleReasons:  "0x0000000000000020",
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.meta.RecordSample("local-dev", now); err != nil {
		t.Fatal(err)
	}
	if err := app.meta.RecordAgentConfig("local-dev", sanitizeAgentConfigReport("local-dev", model.AgentConfigReport{
		AgentVersion:          model.AgentVersion,
		CollectedAt:           now,
		Hostname:              "diagnostic-agent",
		OS:                    "linux",
		OSVersion:             "test-os",
		Architecture:          "amd64",
		Runtime:               "go-test",
		ExecutablePath:        "/opt/gpufleet/gpufleet-agent",
		WorkingDirectory:      "/opt/gpufleet",
		ServerURL:             "https://agent:local-dev-secret@example.com:9008",
		NvidiaSMICommand:      "nvidia-smi",
		NvidiaSMIResolvedPath: "/usr/bin/nvidia-smi",
		NvidiaSMIVersion:      "NVIDIA-SMI test",
		SampleIntervalSeconds: 5,
		ConfigIntervalSeconds: 3600,
		ProcessesEnabled:      true,
		GzipEnabled:           true,
		QueuePath:             "/var/lib/gpufleet-agent/queue",
		GPUs: []model.AgentGPUConfig{{
			GPUID:         "gpu0",
			Name:          "NVIDIA Diagnostic GPU",
			DriverVersion: "999.1",
		}},
	})); err != nil {
		t.Fatal(err)
	}
	if err := app.meta.RecordAgentUpdateEvent("local-dev", model.AgentUpdateEvent{
		Status:         "failed",
		CurrentVersion: "1.0.14",
		TargetVersion:  version.Version,
		ManifestURL:    "https://agent-update:local-dev-secret@example.com/manifest.json",
		Message:        "download failed",
	}); err != nil {
		t.Fatal(err)
	}
	commandLine := "python train.py --token=local-dev-secret --url=https://user:local-dev-secret@example.com/run"
	username := "diagnostic-user"
	if err := app.processes.Replace(model.ProcessBatch{
		DeviceID:  "local-dev",
		Timestamp: now,
		Processes: []model.ProcessSnapshot{{
			GPUID:           "gpu0",
			PID:             4321,
			ProcessName:     "python",
			UsedMemoryBytes: 1024,
			Username:        &username,
			CommandLine:     &commandLine,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.meta.RecordGuestVisit(GuestVisit{
		At:          now,
		RemoteIP:    "203.0.113.99",
		UserAgent:   "diagnostic-agent-test",
		Path:        "/guest",
		Fingerprint: "fp-test",
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.meta.UpdateHeartbeat("local-dev", func(device *Device) {
		device.LastRemoteAddr = "203.0.113.42:12345"
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.meta.RecordTelemetryError(
		time.Now().UTC(),
		time.Now().UTC().Add(time.Hour),
		`Post "https://gpufleet-telemetry.example/v1/report": proxy http://proxy-user:local-dev-secret@127.0.0.1:7890 refused connection`,
	); err != nil {
		t.Fatal(err)
	}
	diagnostics := downloadZipFileContents(t, handler, cookie, "/api/v1/admin/diagnostics/download")
	raw, ok := diagnostics["diagnostics.json"]
	if !ok {
		t.Fatalf("expected diagnostics.json in diagnostics download, got %+v", diagnostics)
	}
	reportText := string(raw)
	for _, forbidden := range []string{"local-dev-secret", "PRIVATE KEY", "203.0.113.42"} {
		if strings.Contains(reportText, forbidden) {
			t.Fatalf("diagnostics report leaked %q: %s", forbidden, reportText)
		}
	}
	var report diagnosticsReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if report.DiagnosticsSchemaVersion != diagnosticsSchemaVersion || report.DiagnosticsLevel != diagnosticsLevelStandard || report.Advanced != nil {
		t.Fatalf("unexpected diagnostics level metadata: %+v", report)
	}
	if report.Product != version.Product || report.Version != version.Version || report.Runtime.GoVersion == "" || report.Storage.DatabaseSizeBytes == 0 || len(report.Devices) == 0 {
		t.Fatalf("unexpected diagnostics report summary: %+v", report)
	}
	if report.HealthSummary.GPUCount != 1 || report.HealthSummary.ThrottledGPUCount != 1 || report.HealthSummary.PCIeDegradedGPUCount != 1 || len(report.MetricWindows) != 2 || len(report.AgentConfigs) != 1 {
		t.Fatalf("expected expanded standard diagnostics fields, got health=%+v windows=%+v agent=%+v", report.HealthSummary, report.MetricWindows, report.AgentConfigs)
	}
	if report.Service.UpdateProxy != "http://redacted:redacted@127.0.0.1:7890" {
		t.Fatalf("expected redacted update proxy, got %q", report.Service.UpdateProxy)
	}
	if !report.Telemetry.ProxyConfigured || !strings.Contains(report.Telemetry.LastError, "redacted:redacted") {
		t.Fatalf("expected diagnostics telemetry state with redacted proxy error, got %+v", report.Telemetry)
	}
	if report.Update == nil || report.Update.Remote != "https://redacted:redacted@example.com/stlin256/GPU-Fleet.git" {
		t.Fatalf("expected cached update status with redacted remote, got %+v", report.Update)
	}
	foundMaskedAuditIP := false
	for _, event := range report.Audit {
		if event.RemoteIP == "203.0.113.x" {
			foundMaskedAuditIP = true
			break
		}
	}
	if !foundMaskedAuditIP {
		t.Fatalf("expected masked audit remote IP, got %+v", report.Audit)
	}
	advancedDiagnostics := downloadZipFileContents(t, handler, cookie, "/api/v1/admin/diagnostics/download?level=advanced")
	advancedRaw := advancedDiagnostics["diagnostics.json"]
	advancedText := string(advancedRaw)
	for _, forbidden := range []string{"local-dev-secret", "203.0.113.42", "203.0.113.99"} {
		if strings.Contains(advancedText, forbidden) {
			t.Fatalf("advanced diagnostics report leaked %q: %s", forbidden, advancedText)
		}
	}
	var advancedReport diagnosticsReport
	if err := json.Unmarshal(advancedRaw, &advancedReport); err != nil {
		t.Fatal(err)
	}
	if advancedReport.DiagnosticsLevel != diagnosticsLevelAdvanced || advancedReport.Advanced == nil || len(advancedReport.Advanced.AgentConfigReports) != 1 || len(advancedReport.Advanced.ProcessDetails) != 1 || len(advancedReport.Advanced.GuestVisits) != 1 {
		t.Fatalf("expected advanced diagnostics details, got %+v", advancedReport)
	}
	if !strings.Contains(advancedReport.Advanced.ProcessDetails[0].CommandLine, "--token=redacted") || strings.Contains(advancedReport.Advanced.AgentConfigReports[0].ServerURL, "local-dev-secret") {
		t.Fatalf("expected advanced details to redact sensitive values, got process=%q server=%q", advancedReport.Advanced.ProcessDetails[0].CommandLine, advancedReport.Advanced.AgentConfigReports[0].ServerURL)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/diagnostics/download?level=unknown", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected unsupported diagnostics level to return 400, got %d", rec.Code)
	}
}

func TestRecordSampleDoesNotRegressAfterOfflineReplay(t *testing.T) {
	root := t.TempDir()
	app := newTestApp(t, root, filepath.Join(root, "missing-web"))
	newer := time.Now().UTC().Truncate(time.Second)
	older := newer.Add(-15 * time.Minute)

	if err := app.meta.RecordSample("local-dev", newer); err != nil {
		t.Fatal(err)
	}
	if err := app.meta.RecordSample("local-dev", older); err != nil {
		t.Fatal(err)
	}

	var device Device
	for _, item := range app.meta.ListDevices() {
		if item.ID == "local-dev" {
			device = item
			break
		}
	}
	if !device.LastSampleAt.Equal(newer) {
		t.Fatalf("offline replay should not move LastSampleAt backwards: got %s want %s", device.LastSampleAt, newer)
	}
}

func TestMetricsStoreSkipsDuplicateReplaySamples(t *testing.T) {
	root := t.TempDir()
	metricsDir := filepath.Join(root, "metrics")
	store, err := NewMetricsStore(metricsDir, 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sampleAt := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	util := 42.0
	batch := model.SampleBatch{
		DeviceID:     "rig-replay",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{{
			Timestamp: sampleAt,
			GPUs: []model.GPUStatus{{
				GPUID:                 "0",
				Name:                  "NVIDIA Replay GPU",
				MemoryTotalBytes:      16 * 1024 * 1024 * 1024,
				MemoryUsedBytes:       4 * 1024 * 1024 * 1024,
				UtilizationGPUPercent: &util,
			}},
		}},
	}
	if err := store.AppendBatch(batch); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewMetricsStore(metricsDir, 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.AppendBatch(batch); err != nil {
		t.Fatal(err)
	}

	points, err := reopened.Series("rig-replay", "0", sampleAt.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 {
		t.Fatalf("expected duplicate replay sample to be skipped, got %d points: %+v", len(points), points)
	}
	stats, err := reopened.Stats("rig-replay", sampleAt.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].SampleCount != 1 {
		t.Fatalf("expected duplicate replay sample to be counted once, got %+v", stats)
	}
}
func TestMetricsStoreCompactsColdSegmentsAndCleansBySegmentTime(t *testing.T) {
	root := t.TempDir()
	store, err := NewMetricsStore(filepath.Join(root, "metrics"), 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Hour)
	oldAt := now.Add(-8 * 24 * time.Hour)
	expiredAt := now.Add(-31 * 24 * time.Hour)
	util := 42.0
	power := 188.5
	batchFor := func(at time.Time) model.SampleBatch {
		return model.SampleBatch{
			DeviceID:     "rig-compact",
			AgentVersion: model.AgentVersion,
			Samples: []model.GPUSample{{
				Timestamp: at,
				GPUs: []model.GPUStatus{{
					GPUID:                 "0",
					UUIDHash:              "uuid-compact",
					Name:                  "NVIDIA Test GPU",
					DriverVersion:         "999.1",
					MemoryTotalBytes:      24 * 1024 * 1024 * 1024,
					MemoryUsedBytes:       6 * 1024 * 1024 * 1024,
					UtilizationGPUPercent: &util,
					PowerDrawWatts:        &power,
				}},
			}},
		}
	}

	if err := store.AppendBatch(batchFor(oldAt)); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendBatch(batchFor(oldAt.Add(10 * time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendBatch(batchFor(expiredAt)); err != nil {
		t.Fatal(err)
	}
	expiredPath := filepath.Join(root, "metrics", "samples-"+expiredAt.Format("2006010215")+".jsonl.gz")
	if err := os.Chtimes(expiredPath, now, now); err != nil {
		t.Fatal(err)
	}

	store.lastCleanup = now.Add(-2 * time.Hour)
	if err := store.AppendBatch(batchFor(now)); err != nil {
		t.Fatal(err)
	}

	oldPath := filepath.Join(root, "metrics", "samples-"+oldAt.Format("2006010215")+".jsonl.gz")
	file, err := os.Open(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	gr, err := gzip.NewReader(file)
	if err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if gr.Header.Comment != compactSegmentComment {
		_ = gr.Close()
		_ = file.Close()
		t.Fatalf("expected cold segment to be compacted, got comment %q", gr.Header.Comment)
	}
	_ = gr.Close()
	_ = file.Close()

	points, err := store.Series("rig-compact", "0", oldAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(points) < 3 {
		t.Fatalf("expected compacted data to remain readable, got %d points", len(points))
	}
	if _, err := os.Stat(expiredPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected expired segment to be deleted by segment time, got err=%v", err)
	}
	if days := store.StoredDays(); days < 8 || days > 10 {
		t.Fatalf("expected stored days to reflect metric segment span, got %d", days)
	}
}

func TestMetricsStoreRecoversInterruptedSegmentCompactionBackup(t *testing.T) {
	root := t.TempDir()
	metricsDir := filepath.Join(root, "metrics")
	store, err := NewMetricsStore(metricsDir, 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sampleAt := time.Now().UTC().Add(-8 * 24 * time.Hour).Truncate(time.Hour)
	util := 51.0
	if err := store.AppendBatch(model.SampleBatch{
		DeviceID:     "rig-recover",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{{
			Timestamp: sampleAt,
			GPUs: []model.GPUStatus{{
				GPUID:                 "0",
				Name:                  "NVIDIA Recovery GPU",
				UtilizationGPUPercent: &util,
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	segmentPath := filepath.Join(metricsDir, "samples-"+sampleAt.Format("2006010215")+".jsonl.gz")
	backupPath := segmentPath + compactSegmentBackup
	tmpPath := segmentPath + compactSegmentTmp
	if err := os.Rename(segmentPath, backupPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpPath, []byte("interrupted compact segment"), 0600); err != nil {
		t.Fatal(err)
	}

	recovered, err := NewMetricsStore(metricsDir, 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(segmentPath); err != nil {
		t.Fatalf("expected segment to be restored from backup: %v", err)
	}
	if _, err := os.Stat(backupPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected consumed backup to be removed, got err=%v", err)
	}
	if _, err := os.Stat(tmpPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected interrupted temp segment to be removed, got err=%v", err)
	}
	points, err := recovered.Series("rig-recover", "0", sampleAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || points[0].UtilizationGPUPercent == nil || *points[0].UtilizationGPUPercent != util {
		t.Fatalf("expected restored segment to remain readable, got %+v", points)
	}
}

func TestMetricsStoreSeriesRollupCoversThirtyDayBoundary(t *testing.T) {
	root := t.TempDir()
	store, err := NewMetricsStore(filepath.Join(root, "metrics"), 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	util := 61.0
	power := 244.0
	sampleAt := time.Now().UTC().Add(-hourRollupAge + 2*time.Minute)
	if err := store.AppendBatch(model.SampleBatch{
		DeviceID:     "rig-rollup",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{{
			Timestamp: sampleAt,
			GPUs: []model.GPUStatus{{
				GPUID:                 "0",
				UUIDHash:              "uuid-rollup",
				Name:                  "NVIDIA Rollup GPU",
				DriverVersion:         "999.1",
				MemoryTotalBytes:      24 * 1024 * 1024 * 1024,
				MemoryUsedBytes:       8 * 1024 * 1024 * 1024,
				UtilizationGPUPercent: &util,
				PowerDrawWatts:        &power,
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	segmentPath := filepath.Join(root, "metrics", "samples-"+sampleAt.Format("2006010215")+".jsonl.gz")
	if err := os.Remove(segmentPath); err != nil {
		t.Fatal(err)
	}

	points, err := store.SeriesRollup("rig-rollup", "0", time.Now().UTC().Add(-hourRollupAge))
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 {
		t.Fatalf("expected 30-day boundary query to use rollup index, got %d points", len(points))
	}
	if points[0].UtilizationGPUPercent == nil || *points[0].UtilizationGPUPercent != util {
		t.Fatalf("unexpected rollup point: %+v", points[0])
	}
}

func TestMetricsStoreSeriesRollupUsesQuarterHourForSevenDays(t *testing.T) {
	root := t.TempDir()
	store, err := NewMetricsStore(filepath.Join(root, "metrics"), 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	firstUtil := 25.0
	secondUtil := 75.0
	now := time.Now().UTC()
	firstAt := now.Add(-48 * time.Hour).Truncate(time.Hour).Add(4 * time.Minute)
	secondAt := firstAt.Add(15 * time.Minute)
	if err := store.AppendBatch(model.SampleBatch{
		DeviceID:     "rig-quarter-rollup",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{
			{
				Timestamp: firstAt,
				GPUs: []model.GPUStatus{{
					GPUID:                 "0",
					Name:                  "NVIDIA Quarter GPU",
					UtilizationGPUPercent: &firstUtil,
				}},
			},
			{
				Timestamp: secondAt,
				GPUs: []model.GPUStatus{{
					GPUID:                 "0",
					Name:                  "NVIDIA Quarter GPU",
					UtilizationGPUPercent: &secondUtil,
				}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "metrics", "samples-"+firstAt.Format("2006010215")+".jsonl.gz")); err != nil {
		t.Fatal(err)
	}

	points, err := store.SeriesRollup("rig-quarter-rollup", "0", now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 {
		t.Fatalf("expected 7-day query to use 15-minute rollup buckets, got %+v", points)
	}
	if !points[0].Timestamp.Equal(firstAt.Truncate(15*time.Minute)) || !points[1].Timestamp.Equal(secondAt.Truncate(15*time.Minute)) {
		t.Fatalf("unexpected quarter-hour timestamps: %+v", points)
	}
	if points[0].UtilizationGPUPercent == nil || *points[0].UtilizationGPUPercent != firstUtil || points[1].UtilizationGPUPercent == nil || *points[1].UtilizationGPUPercent != secondUtil {
		t.Fatalf("unexpected quarter-hour rollup values: %+v", points)
	}
}

func TestMetricsStoreStatsRollupCoversThirtyDayBoundary(t *testing.T) {
	root := t.TempDir()
	store, err := NewMetricsStore(filepath.Join(root, "metrics"), 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	util := 61.0
	power := 244.0
	sampleAt := time.Now().UTC().Add(-hourRollupAge + 2*time.Minute)
	if err := store.AppendBatch(model.SampleBatch{
		DeviceID:     "rig-rollup",
		AgentVersion: model.AgentVersion,
		Samples: []model.GPUSample{{
			Timestamp: sampleAt,
			GPUs: []model.GPUStatus{{
				GPUID:                 "0",
				UUIDHash:              "uuid-rollup",
				Name:                  "NVIDIA Rollup GPU",
				DriverVersion:         "999.1",
				MemoryTotalBytes:      24 * 1024 * 1024 * 1024,
				MemoryUsedBytes:       8 * 1024 * 1024 * 1024,
				UtilizationGPUPercent: &util,
				PowerDrawWatts:        &power,
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	segmentPath := filepath.Join(root, "metrics", "samples-"+sampleAt.Format("2006010215")+".jsonl.gz")
	if err := os.Remove(segmentPath); err != nil {
		t.Fatal(err)
	}

	stats, err := store.Stats("rig-rollup", time.Now().UTC().Add(-hourRollupAge))
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 {
		t.Fatalf("expected 30-day boundary stats to use rollup index, got %d rows", len(stats))
	}
	if stats[0].SampleCount != 1 || stats[0].AverageUtilizationPercent == nil || *stats[0].AverageUtilizationPercent != util {
		t.Fatalf("unexpected rollup stats: %+v", stats[0])
	}
}

func TestMetricsStoreSegmentLocksDoNotBlockUnrelatedWrites(t *testing.T) {
	root := t.TempDir()
	store, err := NewMetricsStore(filepath.Join(root, "metrics"), 1, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.lastCleanup = time.Now()
	store.mu.Unlock()

	oldSegment := time.Now().UTC().Add(-2 * time.Hour).Format("2006010215")
	readLock := store.segmentLockForName(oldSegment)
	readLock.RLock()
	defer readLock.RUnlock()

	done := make(chan error, 1)
	go func() {
		util := 33.0
		done <- store.AppendBatch(model.SampleBatch{
			DeviceID:     "rig-lock",
			AgentVersion: model.AgentVersion,
			Samples: []model.GPUSample{{
				Timestamp: time.Now().UTC(),
				GPUs: []model.GPUStatus{{
					GPUID:                 "0",
					Name:                  "NVIDIA Test GPU",
					UtilizationGPUPercent: &util,
				}},
			}},
		})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("append to a different segment was blocked by an unrelated segment read lock")
	}
}

func BenchmarkMetricsStoreThirtyDayStatsFromRollup(b *testing.B) {
	root := b.TempDir()
	store, err := NewMetricsStore(filepath.Join(root, "metrics"), 1, 30*24*time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Hour)
	for deviceIndex := 0; deviceIndex < 20; deviceIndex++ {
		deviceID := "bench-device-" + strconv.Itoa(deviceIndex)
		batch := model.SampleBatch{
			DeviceID:     deviceID,
			AgentVersion: model.AgentVersion,
			Samples:      make([]model.GPUSample, 0, 30*24),
		}
		for hour := 0; hour < 30*24; hour++ {
			at := now.Add(-time.Duration(hour) * time.Hour)
			sample := model.GPUSample{
				Timestamp: at,
				GPUs:      make([]model.GPUStatus, 0, 4),
			}
			for gpuIndex := 0; gpuIndex < 4; gpuIndex++ {
				util := float64((deviceIndex + gpuIndex + hour) % 100)
				power := 120 + float64(gpuIndex*25)
				temp := 60 + float64(gpuIndex*3)
				sample.GPUs = append(sample.GPUs, model.GPUStatus{
					GPUID:                 "gpu" + strconv.Itoa(gpuIndex),
					Name:                  "Benchmark GPU",
					MemoryTotalBytes:      24 * 1024 * 1024 * 1024,
					MemoryUsedBytes:       uint64(4+gpuIndex) * 1024 * 1024 * 1024,
					UtilizationGPUPercent: &util,
					TemperatureCelsius:    &temp,
					PowerDrawWatts:        &power,
				})
			}
			batch.Samples = append(batch.Samples, sample)
		}
		if err := store.AppendBatch(batch); err != nil {
			b.Fatal(err)
		}
	}
	since := now.Add(-30 * 24 * time.Hour)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stats, err := store.Stats("", since)
		if err != nil {
			b.Fatal(err)
		}
		if len(stats) != 80 {
			b.Fatalf("expected 80 GPU stat rows, got %d", len(stats))
		}
	}
}

func newTestApp(t *testing.T, root, webDir string) *App {
	t.Helper()
	return newTestAppWithRepo(t, root, webDir, "")
}

func newTestAppWithRepo(t *testing.T, root, webDir, repoDir string) *App {
	t.Helper()
	app, _, err := NewApp(Config{
		DataDir:              filepath.Join(root, "data"),
		WebDir:               webDir,
		RepoDir:              repoDir,
		MinFreeBytes:         1,
		Retention:            time.Hour,
		AdminPassword:        "admin-test",
		BootstrapDeviceID:    "local-dev",
		BootstrapSecret:      "local-dev-secret",
		DisableUpdateMonitor: true,
		DisableTelemetry:     true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=Never")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, output)
	}
	return string(output)
}

func loginCookie(t *testing.T, handler http.Handler) *http.Cookie {
	t.Helper()
	rec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]string{"password": "admin-test"}, nil, http.StatusOK, nil)
	return sessionCookie(t, rec)
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	cookies := rec.Result().Cookies()
	for _, cookie := range cookies {
		if cookie.Name == "gpufleet_session" {
			return cookie
		}
	}
	t.Fatal("missing session cookie")
	return nil
}

func downloadZipEntries(t *testing.T, handler http.Handler, cookie *http.Cookie) map[string]bool {
	t.Helper()
	contents := downloadZipFileContents(t, handler, cookie, "/api/v1/admin/database/download")
	entries := map[string]bool{}
	for name := range contents {
		entries[name] = true
	}
	return entries
}

func downloadZipFileContents(t *testing.T, handler http.Handler, cookie *http.Cookie, path string) map[string][]byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: expected 200, got %d with body %q", path, rec.Code, rec.Body.String())
	}
	reader, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string][]byte{}
	for _, file := range reader.File {
		rc, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		contents[file.Name] = body
	}
	return contents
}

func testCertificate(t *testing.T) ([]byte, []byte, time.Time) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	notAfter := time.Now().UTC().Add(90 * 24 * time.Hour).Truncate(time.Second)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "gpufleet.test"},
		NotBefore:    time.Now().UTC().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return certPEM, keyPEM, notAfter
}

func sameSecond(left, right time.Time) bool {
	return left.UTC().Truncate(time.Second).Equal(right.UTC().Truncate(time.Second))
}

func assertFloatNear(t *testing.T, got, want, tolerance float64) {
	t.Helper()
	diff := got - want
	if diff < 0 {
		diff = -diff
	}
	if diff > tolerance {
		t.Fatalf("expected %.6f to be within %.6f of %.6f", got, tolerance, want)
	}
}

func doJSON(t *testing.T, handler http.Handler, method, path string, body any, cookie *http.Cookie, wantStatus int, out any) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONFrom(t, handler, "", method, path, body, cookie, wantStatus, out)
}

func doJSONFrom(t *testing.T, handler http.Handler, remoteAddr, method, path string, body any, cookie *http.Cookie, wantStatus int, out any) *httptest.ResponseRecorder {
	t.Helper()
	raw := []byte("{}")
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
		if method == http.MethodPost || method == http.MethodPatch || method == http.MethodDelete || method == http.MethodPut {
			req.Header.Set("Origin", "http://example.com")
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("%s %s: expected status %d, got %d with body %q", method, path, wantStatus, rec.Code, rec.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}
	return rec
}

func assertRetryAfter(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header, got headers %+v", rec.Header())
	}
	var body model.APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode retry body: %v", err)
	}
	if body.RetryAfterSeconds <= 0 {
		t.Fatalf("expected retry_after_seconds > 0, got %+v", body)
	}
}

func assertAuditType(t *testing.T, app *App, eventType string) {
	t.Helper()
	for _, event := range app.meta.RecentAuditEvents(100) {
		if event.Type == eventType {
			return
		}
	}
	t.Fatalf("expected audit event %q, got %+v", eventType, app.meta.RecentAuditEvents(100))
}

func assertSignedHeartbeat(t *testing.T, handler http.Handler, deviceID, secret string, wantStatus int) {
	t.Helper()
	heartbeat := model.Heartbeat{
		AgentVersion: model.AgentVersion,
		Hostname:     "test-host",
		OS:           "windows",
		GPUCount:     1,
		Timestamp:    time.Now().UTC(),
	}
	body, err := json.Marshal(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/heartbeat", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if err := auth.AttachSignedHeaders(req, body, deviceID, secret, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("signed heartbeat: expected status %d, got %d with body %q", wantStatus, rec.Code, rec.Body.String())
	}
}

func assertStatusAndBody(t *testing.T, handler http.Handler, path string, wantStatus int, wantBody string) {
	t.Helper()
	body := responseBody(t, handler, path, wantStatus)
	if !strings.Contains(body, wantBody) {
		t.Fatalf("%s: expected response to contain %q, got %q", path, wantBody, body)
	}
}

func responseBody(t *testing.T, handler http.Handler, path string, wantStatus int) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("%s: expected status %d, got %d with body %q", path, wantStatus, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func responseBodyWithCookie(t *testing.T, handler http.Handler, path string, cookie *http.Cookie, wantStatus int) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("%s: expected status %d, got %d with body %q", path, wantStatus, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

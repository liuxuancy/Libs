package configcenter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePlatform 假的平台：记下收到的请求，按设定的内容回。
type fakePlatform struct {
	content      string
	eTag         string
	fullResponse int
	report       StatusReport
}

func (platform *fakePlatform) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Header.Get("Authorization") != "Bearer sgcc_test" {
		writer.WriteHeader(http.StatusUnauthorized)
		_, _ = writer.Write([]byte(`{"code":401,"msg":"应用密钥无效或已吊销","data":null}`))
		return
	}
	switch request.URL.Path {
	case ConfigsPath:
		if request.Header.Get("If-None-Match") == platform.eTag {
			writer.WriteHeader(http.StatusNotModified)
			return
		}
		platform.fullResponse++
		writer.Header().Set("ETag", platform.eTag)
		_, _ = writer.Write([]byte(platform.content))
	case StatusReportPath:
		_ = json.NewDecoder(request.Body).Decode(&platform.report)
		_, _ = writer.Write([]byte(`{"code":0,"msg":"ok","data":null}`))
	}
}

func newTestHTTPSource(t *testing.T, serverURL, accessKey string) *HTTPSource {
	t.Helper()
	source, err := NewHTTPSource(serverURL, accessKey)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestHTTPSourceReusesContentWhenNotModified(t *testing.T) {
	platform := &fakePlatform{eTag: `"v1"`, content: `{"code":0,"msg":"ok","data":{"items":[{"id":1,"name":"ai_chat","version":3,"content":"{}"}]}}`}
	server := httptest.NewServer(platform)
	defer server.Close()
	// 地址末尾多一个斜杠也要能用
	source := newTestHTTPSource(t, server.URL+"/", "sgcc_test")
	for range 3 {
		configs, err := source.FetchPublishedConfigs(t.Context())
		if err != nil || len(configs) != 1 || configs[0].Version != 3 {
			t.Fatalf("取到的内容不对：%+v %v", configs, err)
		}
	}
	if platform.fullResponse != 1 {
		t.Errorf("没变化时不应重复传内容，实际传了 %d 次", platform.fullResponse)
	}
	report := StatusReport{InstanceName: "host-1", Statuses: []ConfigStatus{{ConfigName: "ai_chat", UsedVersion: 3}}}
	if err := source.ReportConfigStatuses(t.Context(), report); err != nil || platform.report.Statuses[0].UsedVersion != 3 {
		t.Errorf("上报不对：%+v %v", platform.report, err)
	}
}

func TestHTTPSourceErrors(t *testing.T) {
	webPage := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { _, _ = writer.Write([]byte("<html></html>")) })
	otherJSON := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { _, _ = writer.Write([]byte(`{}`)) })
	redirect := http.RedirectHandler("https://example.com/", http.StatusMovedPermanently)
	cases := []struct {
		name      string
		handler   http.Handler
		wantError string
	}{
		{"密钥不对", &fakePlatform{}, "应用密钥无效或已吊销"},
		{"地址填成了网页", webPage, "不是预期的格式"},
		{"地址填成了别的接口", otherJSON, "不是预期的格式"},
		{"跳转不跟过去", redirect, "301"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(testCase.handler)
			defer server.Close()
			_, err := newTestHTTPSource(t, server.URL, "sgcc_wrong").FetchPublishedConfigs(t.Context())
			if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
				t.Errorf("期望包含 %q，实际 %v", testCase.wantError, err)
			}
			if err != nil && strings.Contains(err.Error(), "sgcc_wrong") {
				t.Error("错误信息里不能带密钥")
			}
		})
	}
}

func TestNewHTTPSourceRejectsBadURL(t *testing.T) {
	for _, serverURL := range []string{"", "example.com", "ftp://example.com"} {
		if _, err := NewHTTPSource(serverURL, "sgcc_test"); err == nil {
			t.Errorf("地址 %q 应该报错", serverURL)
		}
	}
}

// newBackupClient 模拟程序重启：每次都是全新的客户端，只有备份文件是同一个。
func newBackupClient(t *testing.T, center *fakeCenter, backupPath string) (*Client, *Binding[chatSettings]) {
	t.Helper()
	client, err := NewClient(Options{Source: center, Reporter: center, BackupPath: backupPath})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := BindConfig(client, "ai_chat", defaultChatSettings)
	if err != nil {
		t.Fatal(err)
	}
	return client, binding
}

func TestBackupUsedAfterRestart(t *testing.T) {
	backupPath := filepath.Join(t.TempDir(), "sub", "backup.json")
	center := &fakeCenter{}
	center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60}`})
	client, _ := newBackupClient(t, center, backupPath)
	client.fetchOnce(t.Context())

	// 重启后平台连不上：用备份，而且不上报
	center.setConfigs(errors.New("连不上"))
	client, binding := newBackupClient(t, center, backupPath)
	client.fetchOnce(t.Context())
	client.reportOnce(t.Context())
	if got := binding.GetValue(); got.MaxMessages != 60 {
		t.Errorf("应用上备份，实际 %+v", got)
	}
	if len(center.reports) != 0 {
		t.Error("还没连上过平台，不该上报")
	}
	// 平台恢复后换成新的
	center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 2, Content: `{"max_messages": 70}`})
	client.fetchOnce(t.Context())
	if got := binding.GetValue(); got.MaxMessages != 70 {
		t.Errorf("恢复后应用上新版本，实际 %+v", got)
	}
}

func TestBrokenBackupFallsBackToDefault(t *testing.T) {
	backupPath := filepath.Join(t.TempDir(), "backup.json")
	if err := os.WriteFile(backupPath, []byte("{坏的"), 0o600); err != nil {
		t.Fatal(err)
	}
	center := &fakeCenter{fetchError: errors.New("连不上")}
	client, binding := newBackupClient(t, center, backupPath)
	client.fetchOnce(t.Context())
	if got := binding.GetValue(); got.MaxMessages != 40 {
		t.Errorf("备份坏了用默认值，实际 %+v", got)
	}
}

func TestBackupPathSeparatesKeys(t *testing.T) {
	first := getBackupPath("dir", "https://example.com", "sgcc_a")
	second := getBackupPath("dir", "https://example.com", "sgcc_b")
	if first == second || strings.Contains(first, "sgcc_a") {
		t.Errorf("不同密钥的备份要分开，文件名里不能带密钥：%s %s", first, second)
	}
}

func TestInitAndRegister(t *testing.T) {
	binding := Register("ai_chat", defaultChatSettings)
	// 没配地址：不报错、用默认值，也不占用初始化机会
	Init(Config{})
	if got := binding.GetValue(); got.MaxMessages != 40 {
		t.Fatalf("没接入时用默认值，实际 %+v", got)
	}
	platform := &fakePlatform{eTag: `"v1"`, content: `{"code":0,"msg":"ok","data":{"items":[{"id":1,"name":"ai_chat","version":1,"content":"{\"max_messages\":60}"}]}}`}
	server := httptest.NewServer(platform)
	defer server.Close()
	t.Setenv(ServerURLEnv, server.URL)
	t.Setenv(AccessKeyEnv, "sgcc_test")
	t.Setenv(BackupDirEnv, t.TempDir())
	Init(LoadConfigFromEnv())
	if got := binding.GetValue(); got.MaxMessages != 60 {
		t.Errorf("Init 返回时应该已经用上平台的值，实际 %+v", got)
	}
	if late := Register("ai_chat", defaultChatSettings); late.GetValue().MaxMessages != 60 {
		t.Error("Init 之后再声明也要马上拿到平台的值")
	}
}

func TestRejectedVersionAfterRestartUsesBackup(t *testing.T) {
	goodVersion := PublishedConfig{ID: 1, Name: "ai_chat", Version: 7, Content: `{"max_messages": 60}`}
	badVersion := PublishedConfig{ID: 1, Name: "ai_chat", Version: 8, Content: `{"max_messages": 0}`}
	recreatedBad := PublishedConfig{ID: 2, Name: "ai_chat", Version: 1, Content: `{"max_messages": 0}`}
	cases := []struct {
		name            string
		isBoundLate     bool // 先开始取配置、后绑定（溯光自己就是这个顺序）
		afterRestart    PublishedConfig
		wantMaxMessages int
		wantUsedVersion int
	}{
		{"先绑定", false, badVersion, 60, 7},
		{"后绑定", true, badVersion, 60, 7},
		{"删掉重建的不用旧内容", false, recreatedBad, 40, 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			backupPath := filepath.Join(t.TempDir(), "backup.json")
			center := &fakeCenter{}
			center.setConfigs(nil, goodVersion)
			client, _ := newBackupClient(t, center, backupPath)
			client.fetchOnce(t.Context())
			center.setConfigs(nil, badVersion)
			client.fetchOnce(t.Context())

			// 连续重启两次：第一次重启不能把备份改坏
			center.setConfigs(nil, testCase.afterRestart)
			for range 2 {
				client, err := NewClient(Options{Source: center, BackupPath: backupPath})
				if err != nil {
					t.Fatal(err)
				}
				if testCase.isBoundLate {
					client.fetchOnce(t.Context())
				}
				binding, err := BindConfig(client, "ai_chat", defaultChatSettings)
				if err != nil {
					t.Fatal(err)
				}
				client.fetchOnce(t.Context())
				status := binding.getStatus()
				if got := binding.GetValue(); got.MaxMessages != testCase.wantMaxMessages || status.UsedVersion != testCase.wantUsedVersion {
					t.Errorf("用的版本不对：%+v %+v", got, status)
				}
				if status.SeenVersion != testCase.afterRestart.Version || status.ErrorMessage == "" {
					t.Errorf("要上报最新版本用不了：%+v", status)
				}
			}
		})
	}
}

func TestDisabledConfigIsRemovedFromBackup(t *testing.T) {
	backupPath := filepath.Join(t.TempDir(), "backup.json")
	center := &fakeCenter{}
	center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60}`})
	client, _ := newBackupClient(t, center, backupPath)
	client.fetchOnce(t.Context())
	center.setConfigs(nil)
	client.fetchOnce(t.Context())

	center.setConfigs(errors.New("连不上"))
	client, binding := newBackupClient(t, center, backupPath)
	client.fetchOnce(t.Context())
	if got := binding.GetValue(); got.MaxMessages != 40 {
		t.Errorf("停用后重启应该用默认值，实际 %+v", got)
	}
}

// panicSource 自己写的来源出了 bug。
type panicSource struct{ fakeCenter }

func (*panicSource) FetchPublishedConfigs(context.Context) ([]PublishedConfig, error) {
	panic("来源写错了")
}

func TestSourcePanicKeepsProgramRunning(t *testing.T) {
	client, err := NewClient(Options{Source: &panicSource{}})
	if err != nil {
		t.Fatal(err)
	}
	client.fetchOnce(t.Context())
	if !client.isFetchFailing {
		t.Error("panic 应该当成取配置失败")
	}
}

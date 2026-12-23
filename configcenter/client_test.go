package configcenter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type chatSettings struct {
	MaxMessages int      `json:"max_messages"`
	MaxTokens   int      `json:"max_tokens"`
	Tags        []string `json:"tags"`
}

// ValidateConfig 实现 Validator。
func (settings chatSettings) ValidateConfig() error {
	if settings.MaxMessages == 666 {
		panic("校验代码写错了")
	}
	if settings.MaxMessages <= 0 {
		return errors.New("max_messages 要大于 0")
	}
	return nil
}

var defaultChatSettings = chatSettings{MaxMessages: 40, MaxTokens: 500, Tags: []string{"a", "b"}}

// fakeCenter 假的配置中心：既是来源也收上报。
type fakeCenter struct {
	mutex      sync.Mutex
	configs    []PublishedConfig
	fetchError error
	reports    []StatusReport
}

func (center *fakeCenter) FetchPublishedConfigs(context.Context) ([]PublishedConfig, error) {
	center.mutex.Lock()
	defer center.mutex.Unlock()
	return center.configs, center.fetchError
}

func (center *fakeCenter) ReportConfigStatuses(_ context.Context, report StatusReport) error {
	center.mutex.Lock()
	defer center.mutex.Unlock()
	center.reports = append(center.reports, report)
	return nil
}

// setConfigs 换掉配置中心里的内容和取配置时的错误。
func (center *fakeCenter) setConfigs(fetchError error, configs ...PublishedConfig) {
	center.mutex.Lock()
	defer center.mutex.Unlock()
	center.configs, center.fetchError = configs, fetchError
}

func newTestBinding(t *testing.T, center *fakeCenter) (*Client, *Binding[chatSettings]) {
	t.Helper()
	client, err := NewClient(Options{Source: center, Reporter: center, InstanceName: "test-instance"})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := BindConfig(client, "ai_chat", defaultChatSettings)
	if err != nil {
		t.Fatal(err)
	}
	return client, binding
}

func TestApplyNewVersionAndFillMissingFields(t *testing.T) {
	center := &fakeCenter{}
	client, binding := newTestBinding(t, center)
	center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60, "tags": ["x"]}`})
	client.fetchOnce(t.Context())
	got := binding.GetValue()
	if got.MaxMessages != 60 || got.MaxTokens != 500 || len(got.Tags) != 1 {
		t.Fatalf("写了的用新值、没写的用默认值，实际 %+v", got)
	}
	// 删掉配置后回到默认值，默认值里的切片不能被上一版改脏
	center.setConfigs(nil)
	client.fetchOnce(t.Context())
	if got := binding.GetValue(); got.MaxMessages != 40 || strings.Join(got.Tags, ",") != "a,b" {
		t.Fatalf("应回到默认值，实际 %+v", got)
	}
	if status := binding.getStatus(); status != (ConfigStatus{ConfigName: "ai_chat"}) {
		t.Errorf("状态应清空，实际 %+v", status)
	}
}

func TestRejectedVersionKeepsPreviousValue(t *testing.T) {
	cases := []struct {
		name      string
		content   string
		wantError string
	}{
		{"类型写错", `{"max_messages": "60"}`, "max_messages"},
		{"校验不通过", `{"max_messages": 0}`, "max_messages 要大于 0"},
		{"校验代码 panic", `{"max_messages": 666}`, "panic"},
		{"不是 JSON", `{`, "不是合法的 JSON"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			center := &fakeCenter{}
			client, binding := newTestBinding(t, center)
			center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60}`})
			client.fetchOnce(t.Context())
			center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 2, Content: testCase.content})
			client.fetchOnce(t.Context())
			if got := binding.GetValue(); got.MaxMessages != 60 {
				t.Errorf("应继续用上一份，实际 %+v", got)
			}
			status := binding.getStatus()
			if status.SeenVersion != 2 || status.UsedVersion != 1 || !strings.Contains(status.ErrorMessage, testCase.wantError) {
				t.Errorf("状态不对：%+v", status)
			}
			// 修好后能恢复，错误也清掉
			center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 3, Content: `{"max_messages": 70}`})
			client.fetchOnce(t.Context())
			if status := binding.getStatus(); binding.GetValue().MaxMessages != 70 || status.UsedVersion != 3 || status.ErrorMessage != "" {
				t.Errorf("修好后应用上 v3：%+v", status)
			}
		})
	}
}

func TestRecreatedConfigWithSameVersionIsApplied(t *testing.T) {
	center := &fakeCenter{}
	client, binding := newTestBinding(t, center)
	center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60}`})
	client.fetchOnce(t.Context())
	// 删掉重建：版本号还是 1，id 变了
	center.setConfigs(nil, PublishedConfig{ID: 2, Name: "ai_chat", Version: 1, Content: `{"max_messages": 80}`})
	client.fetchOnce(t.Context())
	if got := binding.GetValue(); got.MaxMessages != 80 {
		t.Errorf("重建的配置没用上，实际 %+v", got)
	}
}

func TestFetchFailureKeepsValue(t *testing.T) {
	center := &fakeCenter{}
	client, binding := newTestBinding(t, center)
	center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60}`})
	client.fetchOnce(t.Context())
	center.setConfigs(errors.New("连不上"))
	client.fetchOnce(t.Context())
	if got := binding.GetValue(); got.MaxMessages != 60 {
		t.Errorf("取不到时不能退回默认值，实际 %+v", got)
	}
}

func TestUnknownFieldOnlyWarns(t *testing.T) {
	center := &fakeCenter{}
	client, binding := newTestBinding(t, center)
	center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60, "max_mesages": 1}`})
	client.fetchOnce(t.Context())
	status := binding.getStatus()
	if binding.GetValue().MaxMessages != 60 || status.ErrorMessage != "" || !strings.Contains(status.WarningMessage, "max_mesages") {
		t.Errorf("拼错的字段应该只提醒：%+v", status)
	}
}

func TestBindConfigRejectsInvalidDefault(t *testing.T) {
	client, err := NewClient(Options{Source: &fakeCenter{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BindConfig(client, "ai_chat", chatSettings{}); err == nil {
		t.Error("默认值不合法应该报错")
	}
}

func TestPollingPicksUpNewVersionAndReports(t *testing.T) {
	// synctest 里的时间是假的，等 15 秒不用真等
	synctest.Test(t, func(t *testing.T) {
		center := &fakeCenter{}
		client, err := NewClient(Options{Source: center, Reporter: center, InstanceName: "test-instance"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		client.StartPolling(ctx)
		// 启动之后才绑定也要能用
		binding, err := BindConfig(client, "ai_chat", defaultChatSettings)
		if err != nil {
			t.Fatal(err)
		}
		center.setConfigs(nil, PublishedConfig{ID: 1, Name: "ai_chat", Version: 1, Content: `{"max_messages": 60}`})
		time.Sleep(defaultPollInterval + time.Second)
		synctest.Wait()
		if got := binding.GetValue(); got.MaxMessages != 60 {
			t.Errorf("一个间隔后应用上新版本，实际 %+v", got)
		}
		center.mutex.Lock()
		if len(center.reports) != 1 || center.reports[0].InstanceName != "test-instance" || center.reports[0].Statuses[0].UsedVersion != 1 {
			t.Errorf("上报不对：%+v", center.reports)
		}
		center.mutex.Unlock()
		// 停掉后台协程，否则 synctest 会等它
		cancel()
		synctest.Wait()
	})
}

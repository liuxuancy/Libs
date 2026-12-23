// 一步接入：Init 连上平台，Register 声明要用的配置。整个程序共用一个默认客户端，不用把它一层层传下去。

package configcenter

import (
	"context"
	"log/slog"
	"sync"
)

var (
	// defaultClient Register 登记到它上面；Init 之前没有来源，读到的都是默认值
	defaultClient = newClient()

	initMutex     sync.Mutex
	isInitialized bool
)

// Init 连上配置中心：先取一次配置（最多等 5 秒），之后在后台定时检查。
// 没填地址或密钥、平台连不上都只打日志、不报错：用本地备份或默认值，配置中心出问题不能拖累程序启动。
// 全局只初始化一次：启动时由 main 调用，要在日志配好之后。
func Init(cfg Config) {
	if cfg.ServerURL == "" || cfg.AccessKey == "" {
		slog.Warn("[configcenter] " + ServerURLEnv + " or " + AccessKeyEnv + " is empty, using default values")
		return
	}
	source, err := NewHTTPSource(cfg.ServerURL, cfg.AccessKey)
	if err != nil {
		slog.Error("[configcenter] invalid config, using default values", "err", err)
		return
	}

	initMutex.Lock()
	defer initMutex.Unlock()
	if isInitialized {
		slog.Warn("[configcenter] already initialized, ignored")
		return
	}
	isInitialized = true
	defaultClient.setOptions(Options{
		Source: source, Reporter: source, InstanceName: cfg.InstanceName, PollInterval: cfg.PollInterval,
		BackupPath: getBackupPath(cfg.BackupDir, cfg.ServerURL, cfg.AccessKey),
	})
	defaultClient.StartPolling(context.Background())
}

// Register 声明一份配置和它的默认值，返回的 Binding 用 GetValue 读当前值。可以直接写成包级变量，在 Init 前后调用都行。
// 默认值自己不合法会 panic：这是代码写错了，应该一启动就发现（和 regexp.MustCompile 一个道理）。
func Register[T any](configName string, defaultValue T) *Binding[T] {
	binding, err := BindConfig(defaultClient, configName, defaultValue)
	if err != nil {
		panic(err)
	}
	return binding
}

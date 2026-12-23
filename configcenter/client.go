// Package configcenter 配置中心的 SDK：定时检查配置有没有新版本，业务代码从内存里读，改完配置不用重启。
//
// 读配置永远不等网络、也不会失败：新内容用不了就继续用上一份，一份都没有就用代码里的默认值。
//
// 一般只用三个：启动时 Init(LoadConfigFromEnv())，用 Register 声明配置，再用 GetValue 读。
// 要自己决定配置从哪来（比如直接读库），才用 NewClient + BindConfig。
package configcenter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"
)

const (
	// defaultPollInterval 多久检查一次新版本
	defaultPollInterval = 15 * time.Second
	// requestTimeout 取一次配置、报一次状态各自最多等多久；启动时也最多为它等这么久
	requestTimeout = 5 * time.Second
)

// Options 客户端的配置，除了 Source 都可以不填。
type Options struct {
	Source Source
	// Reporter 不填就不上报使用情况
	Reporter StatusReporter
	// InstanceName 这个程序实例的名字，不填用主机名；同一台机器跑多个实例时要自己起名区分
	InstanceName string
	// PollInterval 多久检查一次，<=0 用默认 15 秒
	PollInterval time.Duration
	// BackupPath 本地备份文件的路径，不填就不备份
	BackupPath string
}

// configBinding 绑定在客户端上的一份配置。不同配置的结构体类型不同，客户端通过这个接口统一处理。
type configBinding interface {
	// applyConfig 换成新看到的内容；published 为 nil 表示配置中心里没有这一份（没发布、停用或删除）
	applyConfig(published *PublishedConfig)
	getStatus() ConfigStatus
}

// Client 定时取配置，分发给绑定在上面的每一份。
type Client struct {
	// options 在 StartPolling 之前设好，之后不再改
	options Options

	// mutex 保护下面几个字段：后台协程在更新，业务代码可能同时在 BindConfig
	mutex sync.Mutex
	// hasFetched 这次启动后至少从来源成功取过一次
	hasFetched bool
	// hasConfigs 手上有内容可用：取到过，或者读到了本地备份。没有时不能把"看不到"当成"配置被删了"
	hasConfigs       bool
	publishedConfigs map[string]PublishedConfig
	bindings         []configBinding
	// goodConfigs 每份配置最近一次真正用上的那一版，也就是本地备份的内容；重启后新版本用不了时靠它接着用旧的
	goodConfigs []PublishedConfig

	// 上一次是不是失败的：只在状态变化时打日志，断线期间不会每 15 秒刷一条
	isFetchFailing  bool
	isReportFailing bool

	// 下面几个只在取配置时用，同一时间只有一个协程在取，不用加锁
	hasLoadedBackup bool
	backupLoadError error
	// savedConfigs 备份文件里现在的内容
	savedConfigs    []PublishedConfig
	isBackupFailing bool
}

// NewClient 创建客户端，还不会去取配置，要再调 StartPolling。
func NewClient(options Options) (*Client, error) {
	if options.Source == nil {
		return nil, errors.New("configcenter: Options.Source 不能为空")
	}
	client := newClient()
	client.setOptions(options)
	return client, nil
}

// newClient 一个还没有来源的客户端，可以先往上绑定配置。
func newClient() *Client {
	return &Client{publishedConfigs: map[string]PublishedConfig{}}
}

// setOptions 补上默认值后存下来。
func (client *Client) setOptions(options Options) {
	if options.InstanceName == "" {
		hostName, err := os.Hostname()
		if err != nil {
			hostName = "unknown"
		}
		options.InstanceName = hostName
	}
	if options.PollInterval <= 0 {
		options.PollInterval = defaultPollInterval
	}
	client.options = options
}

// StartPolling 先同步取一次（最多等 5 秒），再开后台协程定时检查，直到 ctx 结束。
// 第一次没取到也照常返回：程序先用本地备份或默认值跑起来，后台会接着重试。
// 全局只调用一次：启动时由 main 或模块入口调用。
func (client *Client) StartPolling(ctx context.Context) {
	client.fetchOnce(ctx)
	go client.runPolling(ctx)
}

// runPolling 后台循环：每隔一段时间取一次配置，再上报使用情况。
// 第一次上报要等一个间隔：刚启动时各模块可能还没绑定完
func (client *Client) runPolling(ctx context.Context) {
	ticker := time.NewTicker(client.options.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			client.fetchOnce(ctx)
			client.reportOnce(ctx)
		}
	}
}

// fetchOnce 取一次配置并分发。失败时继续用手上的；启动后第一次就失败，用本地备份。
func (client *Client) fetchOnce(ctx context.Context) {
	client.loadBackupOnce()
	fetchedConfigs, err := client.fetchFromSource(ctx)
	if err != nil {
		if !client.isFetchFailing {
			slog.ErrorContext(ctx, "[configcenter] fetch configs failed, keep using current values", "err", err)
		}
		client.isFetchFailing = true
		client.applyBackup(ctx)
		return
	}
	if client.isFetchFailing {
		slog.InfoContext(ctx, "[configcenter] fetch configs recovered")
	}
	client.isFetchFailing = false
	client.applyConfigs(fetchedConfigs, true)
	client.saveBackupIfChanged(ctx, fetchedConfigs)
}

// fetchFromSource 调用来源取配置。来源可以由接入方自己写，panic 也当成取失败，不能带崩整个程序。
func (client *Client) fetchFromSource(ctx context.Context) (configs []PublishedConfig, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			configs, err = nil, fmt.Errorf("取配置时 panic: %v", recovered)
		}
	}()
	fetchCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return client.options.Source.FetchPublishedConfigs(fetchCtx)
}

// applyConfigs 换成新的一批内容，分发给每份绑定。isFetched 为 false 表示来自本地备份。
func (client *Client) applyConfigs(configs []PublishedConfig, isFetched bool) {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	client.hasConfigs = true
	client.hasFetched = client.hasFetched || isFetched
	client.publishedConfigs = make(map[string]PublishedConfig, len(configs))
	for _, published := range configs {
		client.publishedConfigs[published.Name] = published
	}
	for _, binding := range client.bindings {
		client.applyToBinding(binding)
	}
}

// loadBackupOnce 启动后第一次取配置前读本地备份，只读一次。读不了先记下原因：平台连得上时用不着它，不用提醒。
func (client *Client) loadBackupOnce() {
	if client.options.BackupPath == "" || client.hasLoadedBackup {
		return
	}
	client.hasLoadedBackup = true
	client.savedConfigs, client.backupLoadError = loadBackup(client.options.BackupPath)
	client.mutex.Lock()
	defer client.mutex.Unlock()
	client.goodConfigs = client.savedConfigs
}

// applyBackup 启动后还没有内容可用、又取不到配置时，先用本地备份。
func (client *Client) applyBackup(ctx context.Context) {
	if client.options.BackupPath == "" || client.hasUsableConfigs() {
		return
	}
	if client.backupLoadError != nil {
		// 只在第一次失败时提醒，清掉后下一轮不再重复
		slog.WarnContext(ctx, "[configcenter] no usable local backup, using default values", "path", client.options.BackupPath, "err", client.backupLoadError)
		client.backupLoadError = nil
		return
	}
	if len(client.savedConfigs) == 0 {
		return
	}
	client.applyConfigs(client.savedConfigs, false)
	slog.WarnContext(ctx, "[configcenter] using local backup", "path", client.options.BackupPath, "config_count", len(client.savedConfigs))
}

// saveBackupIfChanged 更新"最近用上的版本"，变了才写盘。写不了（比如只读文件系统）不影响使用，只在刚开始失败时提醒一次。
func (client *Client) saveBackupIfChanged(ctx context.Context, fetchedConfigs []PublishedConfig) {
	if client.options.BackupPath == "" {
		return
	}
	goodConfigs := client.refreshGoodConfigs(fetchedConfigs)
	if slices.Equal(client.savedConfigs, goodConfigs) {
		return
	}
	if err := saveBackup(client.options.BackupPath, goodConfigs); err != nil {
		if !client.isBackupFailing {
			slog.WarnContext(ctx, "[configcenter] save local backup failed", "path", client.options.BackupPath, "err", err)
		}
		client.isBackupFailing = true
		return
	}
	client.isBackupFailing = false
	client.savedConfigs = goodConfigs
}

// refreshGoodConfigs 按这次取到的内容更新 goodConfigs：用上了的换成新版本；被拒绝的、代码还没绑定的保留原来那版；
// 停用或删除的（取到的里面没有）去掉，重启后也该用默认值。
func (client *Client) refreshGoodConfigs(fetchedConfigs []PublishedConfig) []PublishedConfig {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	goodConfigs := make([]PublishedConfig, 0, len(fetchedConfigs))
	for _, published := range fetchedConfigs {
		if client.isAppliedEverywhere(published) {
			goodConfigs = append(goodConfigs, published)
		} else if previous, exists := client.getGoodConfig(published); exists {
			goodConfigs = append(goodConfigs, previous)
		}
	}
	client.goodConfigs = goodConfigs
	return goodConfigs
}

// isAppliedEverywhere 这一版是不是至少有一处绑定、而且每处都用上了。调用方要持有 mutex。
func (client *Client) isAppliedEverywhere(published PublishedConfig) bool {
	isBound := false
	for _, binding := range client.bindings {
		status := binding.getStatus()
		if status.ConfigName != published.Name {
			continue
		}
		if status.SeenID != published.ID || status.UsedVersion != published.Version {
			return false
		}
		isBound = true
	}
	return isBound
}

// getGoodConfig 找同一份配置最近用上的那版；id 不同说明是删掉重建的，旧内容不能再用。调用方要持有 mutex。
func (client *Client) getGoodConfig(published PublishedConfig) (PublishedConfig, bool) {
	for _, goodConfig := range client.goodConfigs {
		if goodConfig.Name == published.Name && goodConfig.ID == published.ID {
			return goodConfig, true
		}
	}
	return PublishedConfig{}, false
}

// hasUsableConfigs 手上有没有内容可用：取到过，或者已经用上了备份。
func (client *Client) hasUsableConfigs() bool {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return client.hasConfigs
}

// addBinding 登记一份绑定；已经取到过配置时马上生效，所以绑定和 StartPolling 谁先谁后都行。
func (client *Client) addBinding(binding configBinding) {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	client.bindings = append(client.bindings, binding)
	if client.hasConfigs {
		client.applyToBinding(binding)
	}
}

// applyToBinding 把最近取到的内容交给一份绑定。调用方要持有 mutex。
func (client *Client) applyToBinding(binding configBinding) {
	status := binding.getStatus()
	published, exists := client.publishedConfigs[status.ConfigName]
	if !exists {
		binding.applyConfig(nil)
		return
	}
	// 刚启动、还没用上任何一版：先用上次的好版本打底，这样最新版用不了时不会退回代码默认值
	if goodConfig, hasGoodConfig := client.getGoodConfig(published); hasGoodConfig && status.SeenID == 0 {
		binding.applyConfig(&goodConfig)
	}
	binding.applyConfig(&published)
}

// reportOnce 上报每份绑定的使用情况。一次都没取到过时不报：这时说"在用默认值"会误导人。
func (client *Client) reportOnce(ctx context.Context) {
	report, shouldReport := client.buildStatusReport()
	if !shouldReport {
		return
	}
	// 上报只在后台协程里做，isReportFailing 不用加锁
	if err := client.sendStatusReport(ctx, report); err != nil {
		if !client.isReportFailing {
			slog.WarnContext(ctx, "[configcenter] report statuses failed", "err", err)
		}
		client.isReportFailing = true
		return
	}
	client.isReportFailing = false
}

// sendStatusReport 调用上报方；和取配置一样，panic 当成上报失败。
func (client *Client) sendStatusReport(ctx context.Context, report StatusReport) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("上报时 panic: %v", recovered)
		}
	}()
	reportCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return client.options.Reporter.ReportConfigStatuses(reportCtx, report)
}

// buildStatusReport 拼上报内容；第二个返回值为 false 表示这次不用报。
func (client *Client) buildStatusReport() (StatusReport, bool) {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	if client.options.Reporter == nil || !client.hasFetched || len(client.bindings) == 0 {
		return StatusReport{}, false
	}
	report := StatusReport{InstanceName: client.options.InstanceName}
	for _, binding := range client.bindings {
		report.Statuses = append(report.Statuses, binding.getStatus())
	}
	return report, true
}

// 配置从哪来、状态报到哪去：两个接口和它们传的数据。客户端只认接口，直接读库、走 HTTP 都是换一个实现，业务代码不变。

package configcenter

import "context"

// PublishedConfig 一份已发布、没停用的配置。
type PublishedConfig struct {
	// ID 配置在配置中心里的 id。配置删掉重建后版本号会从 1 重新开始，所以判断"变没变"要 ID 和 Version 一起看
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Version int    `json:"version"`
	Content string `json:"content"` // JSON 原文，最外层是对象
}

// Source 配置来源。
type Source interface {
	// FetchPublishedConfigs 取这个应用在这个环境下全部已发布的配置。停用、删除的不在里面，客户端看不到就改用代码默认值
	FetchPublishedConfigs(ctx context.Context) ([]PublishedConfig, error)
}

// ConfigStatus 这个程序里一份配置的使用情况。
type ConfigStatus struct {
	ConfigName string `json:"config_name"`
	// SeenID / SeenVersion 最近一次从配置中心看到的是哪一版，没有这份配置时都是 0
	SeenID      int64 `json:"seen_id"`
	SeenVersion int   `json:"seen_version"`
	// UsedVersion 现在真正在用的版本，0 表示在用代码默认值。和 SeenVersion 不一样，说明新的那版用不了，还在用旧的
	UsedVersion int `json:"used_version"`
	// ErrorMessage 新的那版为什么用不了；为空表示没问题
	ErrorMessage string `json:"error_message"`
	// WarningMessage 能用，但有值得看一眼的地方，例如写了代码不认识的字段
	WarningMessage string `json:"warning_message"`
}

// StatusReport 一个程序实例的上报内容。
type StatusReport struct {
	InstanceName string         `json:"instance_name"`
	Statuses     []ConfigStatus `json:"statuses"`
}

// StatusReporter 把使用情况报给配置中心，页面上的"生效状态"靠它。
type StatusReporter interface {
	ReportConfigStatuses(ctx context.Context, report StatusReport) error
}

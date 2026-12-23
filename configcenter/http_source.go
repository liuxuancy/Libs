// HTTP 来源：用应用密钥从平台读配置、上报使用情况。接口路径和请求头也写在这里，平台那边引用同一份，两边不会对不上。

package configcenter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	// ConfigsPath 读配置的接口：带上次的 ETag，没变化就回 304，不重复传内容
	ConfigsPath = "/api/config-sdk/configs"
	// StatusReportPath 上报使用情况的接口
	StatusReportPath = "/api/config-sdk/status-report"

	// maxResponseBytes 一次最多读多大的响应，防止对方异常时把内存吃满
	maxResponseBytes = 32 << 20
	// maxErrorTextBytes 出错时最多把多少响应内容放进错误信息
	maxErrorTextBytes = 300
)

// ConfigsResult 读配置接口返回的 data。
type ConfigsResult struct {
	Items []PublishedConfig `json:"items"`
}

// HTTPSource 实现 Source 和 StatusReporter。只由客户端的后台协程按顺序调用，不用加锁。
type HTTPSource struct {
	serverURL  string
	accessKey  string
	httpClient *http.Client

	// 上次取到的内容和它的 ETag，平台回"没变化"时用
	lastETag    string
	lastConfigs []PublishedConfig
}

// NewHTTPSource serverURL 是平台地址，例如 https://example.com；accessKey 是应用密钥。
func NewHTTPSource(serverURL, accessKey string) (*HTTPSource, error) {
	parsedURL, err := url.Parse(serverURL)
	if err != nil || parsedURL.Host == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return nil, fmt.Errorf("configcenter: 平台地址 %q 不对，要写成 https://example.com 这样", serverURL)
	}
	if accessKey == "" {
		return nil, errors.New("configcenter: 应用密钥不能为空")
	}
	return &HTTPSource{
		serverURL: strings.TrimRight(serverURL, "/"), accessKey: accessKey,
		// 不跟着跳转：密钥只发给填的那个地址；地址写成 http 被跳到 https 时会直接报错，提醒改配置
		httpClient: &http.Client{Timeout: requestTimeout, CheckRedirect: rejectRedirect},
	}, nil
}

// rejectRedirect 遇到跳转就停下，把跳转响应当成普通响应返回。
func rejectRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// FetchPublishedConfigs 实现 Source。
func (source *HTTPSource) FetchPublishedConfigs(ctx context.Context) ([]PublishedConfig, error) {
	request, err := source.newRequest(ctx, http.MethodGet, ConfigsPath, nil)
	if err != nil {
		return nil, err
	}
	if source.lastETag != "" {
		request.Header.Set("If-None-Match", source.lastETag)
	}
	response, err := source.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("configcenter: 请求平台失败: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified && source.lastETag != "" {
		return source.lastConfigs, nil
	}
	var result ConfigsResult
	if err := readResponse(response, &result); err != nil {
		return nil, err
	}
	source.lastETag, source.lastConfigs = response.Header.Get("ETag"), result.Items
	return result.Items, nil
}

// ReportConfigStatuses 实现 StatusReporter。
func (source *HTTPSource) ReportConfigStatuses(ctx context.Context, report StatusReport) error {
	body, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("configcenter: 序列化上报内容失败: %w", err)
	}
	request, err := source.newRequest(ctx, http.MethodPost, StatusReportPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := source.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("configcenter: 请求平台失败: %w", err)
	}
	defer response.Body.Close()
	return readResponse(response, nil)
}

// newRequest 拼一个带应用密钥的请求。
func (source *HTTPSource) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, source.serverURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("configcenter: 构造请求失败: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+source.accessKey)
	return request, nil
}

// readResponse 解开平台统一的响应格式 {code, msg, data}，data 解析进 target；target 为 nil 表示不关心 data。
func readResponse(response *http.Response, target any) error {
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("configcenter: 读取平台响应失败: %w", err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("configcenter: 平台响应超过 %d 字节", maxResponseBytes)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("configcenter: 平台返回 %d: %s", response.StatusCode, body[:min(len(body), maxErrorTextBytes)])
	}
	var envelope struct {
		Code *int            `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	// 地址填错时常常拿到一个 200 的网页；不拦住会被当成"一份配置都没有"，全部退回默认值
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Code == nil {
		return errors.New("configcenter: 平台返回的不是预期的格式，检查平台地址是否填对")
	}
	if *envelope.Code != 0 {
		return fmt.Errorf("configcenter: 平台返回错误 %d: %s", *envelope.Code, envelope.Msg)
	}
	if target == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, target); err != nil {
		return fmt.Errorf("configcenter: 解析平台响应失败: %w", err)
	}
	return nil
}

// 把一份配置绑定到一个结构体：内容变了就解析、校验，通过了才换上；业务代码用 GetValue 读当前值。

package configcenter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Validator 配置结构体可以实现它：返回错误时这一版不会被用上，继续用上一份。
type Validator interface {
	ValidateConfig() error
}

// Binding 一份配置和结构体 T 的绑定，可以放心地在多个协程里读。
type Binding[T any] struct {
	// currentValue 当前值。整份替换、从不原地修改，所以读的时候不用加锁，拿到的也一定是完整的一份
	currentValue atomic.Pointer[T]
	defaultValue T
	// defaultJSON 默认值的 JSON：每次解析都从它重新开始，不会把默认值里的切片、map 改脏
	defaultJSON []byte

	// statusMutex 保护 status：后台协程在写，上报时在读
	statusMutex sync.Mutex
	status      ConfigStatus
}

// BindConfig 把配置名绑定到结构体。defaultValue 是代码里的默认值：配置中心没有这份配置时整个用它，
// 有但缺了某个字段时，缺的字段用它的。结构体要能和 JSON 互转，字段写好 json tag。
// 默认值自己通不过 ValidateConfig、或不能转成 JSON 时返回错误，这是代码写错了，应该启动失败。
func BindConfig[T any](client *Client, configName string, defaultValue T) (*Binding[T], error) {
	defaultJSON, err := json.Marshal(defaultValue)
	if err != nil {
		return nil, fmt.Errorf("configcenter: 配置 %s 的默认值不能转成 JSON: %w", configName, err)
	}
	if err := validateValue(&defaultValue); err != nil {
		return nil, fmt.Errorf("configcenter: 配置 %s 的默认值不合法: %w", configName, err)
	}
	binding := &Binding[T]{defaultValue: defaultValue, defaultJSON: defaultJSON, status: ConfigStatus{ConfigName: configName}}
	binding.currentValue.Store(&defaultValue)
	client.addBinding(binding)
	return binding, nil
}

// NewStaticBinding 不连配置中心、值固定不变的绑定，给单测用。
func NewStaticBinding[T any](value T) *Binding[T] {
	binding := &Binding[T]{defaultValue: value}
	binding.currentValue.Store(&value)
	return binding
}

// GetValue 当前值，只读内存。一次业务处理里只取一次、一直用同一份，免得处理到一半配置变了前后对不上。
// 值里有切片、map 时只读，不要改。
func (binding *Binding[T]) GetValue() T {
	return *binding.currentValue.Load()
}

// getStatus 实现 configBinding。
func (binding *Binding[T]) getStatus() ConfigStatus {
	binding.statusMutex.Lock()
	defer binding.statusMutex.Unlock()
	return binding.status
}

// setStatus 换成新的使用情况。
func (binding *Binding[T]) setStatus(status ConfigStatus) {
	binding.statusMutex.Lock()
	defer binding.statusMutex.Unlock()
	binding.status = status
}

// applyConfig 实现 configBinding：和上次看到的是同一版就什么都不做，用不了的那版也不会每轮重试、重复报错。
func (binding *Binding[T]) applyConfig(published *PublishedConfig) {
	status := binding.getStatus()
	if published == nil {
		if status.SeenID == 0 {
			return
		}
		value := binding.defaultValue
		binding.currentValue.Store(&value)
		binding.setStatus(ConfigStatus{ConfigName: status.ConfigName})
		slog.Warn("[configcenter] config disabled or deleted, using default value", "config", status.ConfigName, "previous_version", status.UsedVersion)
		return
	}
	if status.SeenID == published.ID && status.SeenVersion == published.Version {
		return
	}

	nextStatus := ConfigStatus{ConfigName: status.ConfigName, SeenID: published.ID, SeenVersion: published.Version, UsedVersion: status.UsedVersion}
	value, err := binding.parseContent(published.Content)
	if err != nil {
		nextStatus.ErrorMessage = err.Error()
		binding.setStatus(nextStatus)
		slog.Error("[configcenter] new version rejected, keep using current value", "config", status.ConfigName,
			"rejected_version", published.Version, "used_version", status.UsedVersion, "err", err)
		return
	}
	binding.currentValue.Store(value)
	nextStatus.UsedVersion = published.Version
	nextStatus.WarningMessage = getUnknownFieldWarning[T](published.Content)
	binding.setStatus(nextStatus)
	slog.Info("[configcenter] config applied", "config", status.ConfigName, "version", published.Version, "previous_version", status.UsedVersion, "warning", nextStatus.WarningMessage)
}

// parseContent 在默认值的基础上解析新内容并校验。校验是业务写的代码，万一 panic 也当成这一版用不了，不能带崩整个程序。
func (binding *Binding[T]) parseContent(content string) (value *T, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			value, err = nil, fmt.Errorf("解析或校验时 panic: %v", recovered)
		}
	}()
	value = new(T)
	if err := json.Unmarshal(binding.defaultJSON, value); err != nil {
		return nil, fmt.Errorf("还原默认值失败: %w", err)
	}
	if err := json.Unmarshal([]byte(content), value); err != nil {
		return nil, describeParseError(err)
	}
	if err := validateValue(value); err != nil {
		return nil, err
	}
	return value, nil
}

// validateValue 结构体实现了 Validator 就校验，没实现就当通过；值接收者和指针接收者都认。
func validateValue[T any](value *T) error {
	if validator, hasValidator := any(value).(Validator); hasValidator {
		return validator.ValidateConfig()
	}
	return nil
}

// describeParseError 类型写错时说清楚是哪个字段：这句话会显示在页面的生效状态里。
func describeParseError(err error) error {
	var typeError *json.UnmarshalTypeError
	if errors.As(err, &typeError) {
		return fmt.Errorf("%s: 期望 %s，实际是 %s", typeError.Field, typeError.Type, typeError.Value)
	}
	return fmt.Errorf("不是合法的 JSON: %w", err)
}

// getUnknownFieldWarning 内容里写了结构体没有的字段时给一句提醒，多半是字段名拼错了。
// 只提醒不拦：先在页面加字段、再发版代码是正常顺序，拦下来会让整份配置停在旧版本
func getUnknownFieldWarning[T any](content string) string {
	decoder := json.NewDecoder(bytes.NewReader([]byte(content)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(new(T)); err != nil {
		return "有代码不认识的字段，没有生效: " + err.Error()
	}
	return ""
}

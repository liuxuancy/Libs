# configcenter

溯光配置中心的 Go SDK：在网页上改 JSON 配置并发布，程序约 15 秒内自动用上，不用重启。只依赖标准库。

```bash
go get github.com/liuxuancy/Libs/configcenter@v0.1.0
```

git 标签带目录前缀（`configcenter/v0.1.0`），`go get` 写不带前缀的版本号，规则和 `logs` 包一样。

## 接入

**1. 在平台上准备**：建应用 → 建配置并发布 → 在应用设置里创建一个应用密钥（完整内容只显示一次）。

**2. 配两个环境变量**。应用和环境不用填，平台从密钥认得出来：

```bash
CONFIG_CENTER_URL=https://平台地址
CONFIG_CENTER_KEY=sgcc_...
```

**3. 启动时加一行**，在日志配好之后：

```go
configcenter.Init(configcenter.LoadConfigFromEnv())
```

**4. 在用到的地方声明、读取**。写成包级变量也行，在 `Init` 前后都可以：

```go
type ChatConfig struct {
	MaxMessages int `json:"max_messages"`
}

var chatConfig = configcenter.Register("ai_chat", ChatConfig{MaxMessages: 40}) // 40 是默认值

limit := chatConfig.GetValue().MaxMessages // 只读内存；一次业务处理只取一次
```

以后加新配置只重复第 4 步，再到页面上建同名配置。

想拦住不合理的值，给结构体加一个方法（可选），返回错误的那一版不会被用上：

```go
func (config ChatConfig) ValidateConfig() error {
	if config.MaxMessages < 1 {
		return errors.New("max_messages 不能小于 1")
	}
	return nil
}
```

| 环境变量 | 说明 | 不设时 |
|---|---|---|
| `CONFIG_CENTER_URL` | 平台地址，不带接口路径 | 不连平台，全部用默认值 |
| `CONFIG_CENTER_KEY` | 应用密钥，一个密钥只能读一个应用在一个环境下的配置 | 同上 |
| `CONFIG_CENTER_INSTANCE_NAME` | 实例名，页面的生效状态里显示；同一台机器跑多个实例时要各起一个 | 主机名 |
| `CONFIG_CENTER_BACKUP_DIR` | 本地备份放哪；用容器跑的要指到挂载出来的目录，否则重建容器就没了 | 系统的用户缓存目录，没有就放程序文件旁边 |

## 什么情况下用哪个值

| 情况 | 用什么 |
|---|---|
| 配置中心有这份配置 | 它的内容；没写的字段用代码默认值 |
| 没发布、已停用、已删除 | 代码默认值 |
| 新内容类型写错、校验不通过 | 继续用上一份，错误写日志并上报；这时重启也一样，从本地备份接着用上一份 |
| 运行中连不上平台、密钥被吊销 | 继续用手上的 |
| 启动时就连不上平台 | 本地备份，里面是每份配置最近一次真正用上的版本；没有备份就用代码默认值 |
| 内容里有结构体没有的字段 | 正常生效，只提醒：多半是字段名拼错了，或者代码还没发版 |

配置中心出任何问题都不会让程序启动失败，`Init` 最多等 5 秒。

## 注意

- 结构体要能和 JSON 互转：没有 `json` tag 或标了 `json:"-"` 的字段，配置中心管不到
- `GetValue` 拿到的切片、map 只读，不要改
- 默认值自己不合法时 `Register` 会 panic：这是代码写错了，一启动就能发现
- 平台地址要直接写最终的 https 地址，SDK 不跟着跳转，免得密钥被带到别处
- 换了密钥，本地备份会重新存一份；旧文件不会自动删
- 日志走标准库 `log/slog` 的默认 logger，用了 `logs` 包就会一起收集

## 自己决定配置从哪来

实现 `Source`（取配置）和 `StatusReporter`（收使用情况，可选），用 `NewClient` + `BindConfig` 代替 `Init` + `Register`。溯光后端就是这样直接读库的：

```go
client, err := configcenter.NewClient(configcenter.Options{Source: source, Reporter: source})
client.StartPolling(ctx)
chatConfig, err := configcenter.BindConfig(client, "ai_chat", ChatConfig{MaxMessages: 40})
```

// 一步接入的配置：地址、密钥这些从环境变量读。只有地址和密钥必填，应用和环境不用填，平台从密钥认得出来。

package configcenter

import (
	"os"
	"strings"
	"time"
)

// 约定的环境变量名。
const (
	ServerURLEnv    = "CONFIG_CENTER_URL"
	AccessKeyEnv    = "CONFIG_CENTER_KEY"
	InstanceNameEnv = "CONFIG_CENTER_INSTANCE_NAME"
	BackupDirEnv    = "CONFIG_CENTER_BACKUP_DIR"
)

// Config 接入配置，传给 Init。
type Config struct {
	// ServerURL 平台地址，例如 https://example.com，不带接口路径
	ServerURL string
	// AccessKey 在平台的应用设置里创建的应用密钥，一个密钥只能读一个应用在一个环境下的配置
	AccessKey string
	// InstanceName 这个程序实例的名字，不填用主机名；同一台机器跑多个实例时要自己起名区分
	InstanceName string
	// BackupDir 本地备份放哪个目录，不填用系统的用户缓存目录，没有就放在程序文件旁边
	BackupDir string
	// PollInterval 多久检查一次，<=0 用默认 15 秒
	PollInterval time.Duration
}

// LoadConfigFromEnv 按约定的环境变量填好 Config。只读进程的环境变量，不读 .env 文件：用 .env 的程序要先加载它再调用这里。
func LoadConfigFromEnv() Config {
	return Config{
		ServerURL:    strings.TrimSpace(os.Getenv(ServerURLEnv)),
		AccessKey:    strings.TrimSpace(os.Getenv(AccessKeyEnv)),
		InstanceName: strings.TrimSpace(os.Getenv(InstanceNameEnv)),
		BackupDir:    strings.TrimSpace(os.Getenv(BackupDirEnv)),
	}
}

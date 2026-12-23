// 本地备份：把每份配置最近一次真正用上的版本存到磁盘。重启时平台连不上，或者最新版本用不了，就用它，不退回默认值。

package configcenter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// backupDirName 没指定备份目录时，在系统缓存目录或程序文件旁边建的目录名
const backupDirName = "configcenter-backup"

// getBackupPath 备份文件的完整路径；目录没指定、也找不到合适的地方时返回空，表示不备份。
// 文件名用地址和密钥的哈希：同一台机器上不同应用、不同环境的备份不会串。
func getBackupPath(backupDir, serverURL, accessKey string) string {
	if backupDir == "" {
		backupDir = getDefaultBackupDir()
	}
	if backupDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(serverURL + "\n" + accessKey))
	return filepath.Join(backupDir, hex.EncodeToString(sum[:8])+".json")
}

// getDefaultBackupDir 优先用系统的用户缓存目录；用 systemd 跑的服务常常没有 HOME，取不到就放在程序文件旁边。
// 不用系统临时目录：那里别的用户也能写，可能被人提前放一份假的
func getDefaultBackupDir() string {
	if cacheDir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(cacheDir, backupDirName)
	}
	if executablePath, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(executablePath), backupDirName)
	}
	return ""
}

// saveBackup 先写临时文件再改名：写到一半断电，也不会留下半份坏的备份。只有当前用户能读。
func saveBackup(backupPath string, configs []PublishedConfig) error {
	content, err := json.Marshal(ConfigsResult{Items: configs})
	if err != nil {
		return fmt.Errorf("序列化备份失败: %w", err)
	}
	backupDir := filepath.Dir(backupPath)
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return fmt.Errorf("创建备份目录失败: %w", err)
	}
	temporaryFile, err := os.CreateTemp(backupDir, "*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时备份文件失败: %w", err)
	}
	// 改名成功后这里删不到东西，失败时负责清理
	defer os.Remove(temporaryFile.Name())
	if _, err := temporaryFile.Write(content); err != nil {
		temporaryFile.Close()
		return fmt.Errorf("写备份失败: %w", err)
	}
	if err := temporaryFile.Close(); err != nil {
		return fmt.Errorf("写备份失败: %w", err)
	}
	if err := os.Rename(temporaryFile.Name(), backupPath); err != nil {
		return fmt.Errorf("替换备份文件失败: %w", err)
	}
	return nil
}

// loadBackup 读上次存的备份。
func loadBackup(backupPath string) ([]PublishedConfig, error) {
	content, err := os.ReadFile(backupPath)
	if err != nil {
		return nil, err
	}
	var result ConfigsResult
	if err := json.Unmarshal(content, &result); err != nil {
		return nil, fmt.Errorf("备份文件内容不对: %w", err)
	}
	return result.Items, nil
}

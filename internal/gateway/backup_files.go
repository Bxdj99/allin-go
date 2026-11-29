package gateway

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// 备份文件的读写工具。
//
// 移植自上游 BackupFiles.java。
//
// 两条硬要求（照抄上游）：
//  1. **读取必须有上限** —— 备份文件是从外部导入的，可能是任意大小的文件。
//     不设限就等于给了一个「发个大文件把网关撑死」的入口。
//  2. **写入必须原子** —— 先写同目录的临时文件，fsync 后 rename。
//     直接写目标文件的话，写到一半断电/被杀会留下一个损坏的备份，
//     而备份恰恰是「出事时要用的东西」，不能自己先坏掉。

// ErrBackupTooLarge 表示备份文件超过大小上限。
var ErrBackupTooLarge = errors.New("备份文件超过大小上限")

// ReadBackup 从 reader 读备份，超过 limit 报错。
//
// 返回的字节由调用方负责清零（如果含凭据）。
func ReadBackup(r io.Reader, limit int) ([]byte, error) {
	if r == nil {
		return nil, errors.New("备份源为空")
	}
	if limit <= 0 {
		return nil, fmt.Errorf("无效的大小上限: %d", limit)
	}
	// 多读 1 字节用于判断是否超限
	buf, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(buf) > limit {
		return nil, fmt.Errorf("%w（超过 %d 字节）", ErrBackupTooLarge, limit)
	}
	return buf, nil
}

// ReadBackupFile 读一个备份文件，带大小上限。
func ReadBackupFile(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// 先看文件大小，能提前拒绝就不必读
	if info, err := f.Stat(); err == nil && limit > 0 && info.Size() > int64(limit) {
		return nil, fmt.Errorf("%w（文件 %d 字节，上限 %d）", ErrBackupTooLarge, info.Size(), limit)
	}
	return ReadBackup(f, limit)
}

// AtomicWriteBackup 原子地写一个备份文件。
//
// 步骤（照抄上游）：
//  1. 在**同一目录**创建临时文件（跨目录 rename 不是原子操作）；
//  2. 写入内容；
//  3. fsync，确保数据真的落盘；
//  4. rename 覆盖目标；
//  5. fsync 父目录，确保 rename 本身也落盘。
func AtomicWriteBackup(target string, data []byte) error {
	if target == "" {
		return errors.New("目标路径为空")
	}
	dir := filepath.Dir(target)

	tmp, err := os.CreateTemp(dir, ".backup-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()

	// 失败时清理临时文件
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}

	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	// fsync：确保数据落盘，不只是进了页缓存
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("同步临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("替换目标文件失败: %w", err)
	}
	// fsync 父目录：让 rename 这个元数据操作也落盘
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// ZeroBytes 把字节切片清零。
//
// 用于含凭据的缓冲区 —— 虽然 Go 的 GC 不保证不留副本，
// 但主动清零总比什么都不做好。
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

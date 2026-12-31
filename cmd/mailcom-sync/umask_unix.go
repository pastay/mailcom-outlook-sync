//go:build !windows

package main

import "syscall"

// 确保所有新创建的会话/状态文件默认仅属主可读写（等价 process.umask(0o077)）
func applyUmask() {
	syscall.Umask(0o077)
}

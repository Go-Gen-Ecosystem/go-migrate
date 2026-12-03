//go:build unix

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"os"
	"syscall"
)

func localOpenFlags() int { return os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK }
func singleLink(_ *os.File, info os.FileInfo) (bool, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1, nil
}

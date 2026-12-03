//go:build !unix && !windows

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import "os"

func localOpenFlags() int                            { return os.O_RDWR }
func singleLink(*os.File, os.FileInfo) (bool, error) { return false, ErrConfig }

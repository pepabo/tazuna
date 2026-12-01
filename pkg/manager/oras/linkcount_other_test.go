//go:build !unix

package oras

import "os"

func linkCount(os.FileInfo) uint64 { return 0 }

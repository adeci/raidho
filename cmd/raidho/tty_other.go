//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd

package main

import "os"

func disableEcho(*os.File) (func(), bool) { return nil, false }

//go:build !windows

package main

import "log"

func main() { log.Fatal("this program is for Windows: build it with GOOS=windows") }

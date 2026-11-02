//go:build !linux

package main

import (
	"fmt"
	"os"
)

func processLock(string) (*os.File, error) {
	return nil, fmt.Errorf("process lock requires the supported Linux runtime")
}

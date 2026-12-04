//go:build !windows
// +build !windows

package util

import "go.uber.org/zap"

func listAvailableCOMPorts(*zap.SugaredLogger) ([]string, error) {
	return []string{}, nil
}

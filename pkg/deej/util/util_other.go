//go:build !windows && !linux
// +build !windows,!linux

package util

import "errors"

func getCurrentWindowProcessNames() ([]string, error) {
	return nil, errors.New("Not implemented")
}

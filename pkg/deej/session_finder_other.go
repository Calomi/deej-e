//go:build !windows && !linux
// +build !windows,!linux

package deej

import (
	"errors"

	"go.uber.org/zap"
)

type unsupportedSessionFinder struct{}

func newSessionFinder(*zap.SugaredLogger) (SessionFinder, error) {
	return nil, errors.New("Not implemented")
}

func (sf *unsupportedSessionFinder) GetAllSessions() ([]Session, error) {
	return nil, errors.New("Not implemented")
}

func (sf *unsupportedSessionFinder) Release() error {
	return nil
}

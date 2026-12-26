package ui

import (
	"testing"

	"github.com/twtrubiks/ptt-spider-go/logger"
)

func TestStyledLogger_ImplementsInterface(_ *testing.T) {
	var _ logger.Logger = (*StyledLogger)(nil)
	var _ logger.Logger = NewStyledLogger()
}

func TestStyledLogger_NoPanic(t *testing.T) {
	l := NewStyledLogger()

	defer func() {
		if r := recover(); r != nil {
			t.Errorf("StyledLogger panicked: %v", r)
		}
	}()

	l.Info("test %s", "info")
	l.Success("test %d", 1)
	l.Error("test error")
	l.Warn("test %s %s", "a", "b")
}

func TestStyledLogger_NoFormatArgs(t *testing.T) {
	l := NewStyledLogger()

	defer func() {
		if r := recover(); r != nil {
			t.Errorf("StyledLogger panicked with no format args: %v", r)
		}
	}()

	l.Info("simple message")
	l.Success("done")
	l.Error("failed")
	l.Warn("warning")
}

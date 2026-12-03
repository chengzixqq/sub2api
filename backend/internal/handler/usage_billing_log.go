package handler

import (
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"go.uber.org/zap/zapcore"
)

func usageBillingLogLevel(err error) zapcore.Level {
	if errors.Is(err, service.ErrUsageBillingDeferred) {
		return zapcore.WarnLevel
	}
	return zapcore.ErrorLevel
}

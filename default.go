package wlog

import (
	"encoding/json"
	"fmt"

	"github.com/webitel/webitel-go-kit/pkg/logging/redact"
)

// defaultLog manually encodes the log to STDOUT, providing a basic, default logging implementation
// before wlog is fully configured.
func defaultLog(level, msg string, fields ...Field) {
	scope := &redact.Scope{}
	masked := make([]Field, len(fields))
	for i, f := range fields {
		f.String = maskText(scope, f.Key, f.String)
		f.Interface = scope.Attr(f.Key, f.Interface)
		masked[i] = f
	}

	log := struct {
		Level   string  `json:"level"`
		Message string  `json:"msg"`
		Fields  []Field `json:"fields,omitempty"`
	}{
		level,
		scope.Text(msg),
		masked,
	}

	if b, err := json.Marshal(log); err != nil {
		fmt.Printf(`{"level":"error","msg":"failed to encode log message"}%s`, "\n")
	} else {
		fmt.Printf("%s\n", b)
	}
}

func defaultDebugLog(msg string, fields ...Field) {
	defaultLog("debug", msg, fields...)
}

func defaultInfoLog(msg string, fields ...Field) {
	defaultLog("info", msg, fields...)
}

func defaultWarnLog(msg string, fields ...Field) {
	defaultLog("warn", msg, fields...)
}

func defaultErrorLog(msg string, fields ...Field) {
	defaultLog("error", msg, fields...)
}

func defaultCriticalLog(msg string, fields ...Field) {
	// We map critical to error in zap, so be consistent.
	defaultLog("error", msg, fields...)
}

package wlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"

	"github.com/webitel/webitel-go-kit/pkg/logging/redact"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// maskCore masks messages and fields with the scope of a logger before they reach the outputs.
type maskCore struct {
	zapcore.Core
	scope *redact.Scope
}

func (c *maskCore) With(fields []zapcore.Field) zapcore.Core {
	return &maskCore{Core: c.Core.With(maskFields(c.scope, fields)), scope: c.scope}
}

func (c *maskCore) Check(entry zapcore.Entry, checkedEntry *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if checkedEntry = c.Core.Check(entry, checkedEntry); checkedEntry != nil {
		return checkedEntry.Before(entry, c.mask)
	}
	return nil
}

func (c *maskCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	return c.Core.Write(c.mask(entry, fields))
}

func (c *maskCore) mask(entry zapcore.Entry, fields []zapcore.Field) (zapcore.Entry, []zapcore.Field) {
	entry.Message = c.scope.Text(entry.Message)
	return entry, maskFields(c.scope, fields)
}

// maskFields returns a masked copy of fields. Numbers, booleans, times and durations stay as they are.
func maskFields(scope *redact.Scope, fields []zapcore.Field) []zapcore.Field {
	masked := make([]zapcore.Field, 0, len(fields))
	for _, f := range fields {
		switch f.Type {
		case zapcore.StringType:
			f.String = maskText(scope, f.Key, f.String)
		case zapcore.BinaryType:
			f.Interface = []byte(maskText(scope, f.Key, string(f.Interface.([]byte))))
		case zapcore.ErrorType:
			// zap writes a nil pointer as <nil>
			if v := reflect.ValueOf(f.Interface); v.Kind() != reflect.Pointer || !v.IsNil() {
				f.Interface = maskedError{
					err:   f.Interface.(error),
					text:  scope.Text(fmt.Sprint(f.Interface)), // Sprint recovers from panics
					scope: scope,
				}
			}
		case zapcore.ReflectType, zapcore.StringerType, zapcore.ByteStringType,
			zapcore.ObjectMarshalerType, zapcore.ArrayMarshalerType, zapcore.InlineMarshalerType:
			enc := zapcore.NewMapObjectEncoder()
			f.AddTo(enc)
			for _, name := range slices.Sorted(maps.Keys(enc.Fields)) {
				switch v := scope.Attr(name, enc.Fields[name]).(type) {
				case string:
					masked = append(masked, zap.String(name, v))
				case json.RawMessage:
					masked = append(masked, zap.Inline(jsonField{name: name, data: v}))
				default:
					masked = append(masked, zap.Reflect(name, v))
				}
			}
			continue
		}
		masked = append(masked, f)
	}
	return masked
}

func maskText(scope *redact.Scope, name, text string) string {
	return scope.Attr(name, text).(string)
}

// jsonField is written as is by the JSON encoders and as maps and slices by the others.
type jsonField struct {
	name string
	data json.RawMessage
}

func (f jsonField) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	if _, ok := enc.(zapcore.Encoder); ok {
		return enc.AddReflected(f.name, f.data)
	}

	var v any
	d := json.NewDecoder(bytes.NewReader(f.data))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return err
	}
	return enc.AddReflected(f.name, parseNumbers(v))
}

// parseNumbers replaces the numbers in a decoded JSON value, integers stay integers.
func parseNumbers(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k := range v {
			v[k] = parseNumbers(v[k])
		}
	case []any:
		for i := range v {
			v[i] = parseNumbers(v[i])
		}
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if n, err := v.Float64(); err == nil {
			return n
		}
		return v.String()
	}
	return v
}

type maskedError struct {
	err   error
	text  string
	scope *redact.Scope
}

func (e maskedError) Error() string {
	return e.text
}

func (e maskedError) Format(s fmt.State, verb rune) {
	text := e.text
	if _, ok := e.err.(fmt.Formatter); ok {
		text = e.scope.Text(fmt.Sprintf(fmt.FormatString(s, verb), e.err))
	}
	_, _ = io.WriteString(s, text)
}

// ErrorType keeps the type of the original error in the exported record.
func (e maskedError) ErrorType() string {
	return semconv.ErrorType(e.err).Value.AsString()
}

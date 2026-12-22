package wlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/webitel/webitel-go-kit/pkg/logging/redact"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	testSecret = "S3cr3tValue-9f8e7d"
	testURL    = "https://host/path?a=1&access_token=" + testSecret
)

type testUser struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	Age      int    `json:"age"`
}

// verboseError has more text in its %+v form.
type verboseError struct{ text, details string }

func (e *verboseError) Error() string { return e.text }

func (e *verboseError) Format(s fmt.State, verb rune) {
	_, _ = io.WriteString(s, e.text)
	if s.Flag('+') {
		_, _ = io.WriteString(s, e.details)
	}
}

func newTestFileLogger(t *testing.T, json bool, level string) (*Logger, func() string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "test.log")
	log := NewLogger(&LoggerConfiguration{EnableFile: true, FileJson: json, FileLevel: level, FileLocation: path})

	return log, func() string {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			require.NoError(t, err)
		}
		return string(b)
	}
}

// redirectStdout sends stdout to the returned file until the end of the test.
func redirectStdout(t *testing.T) string {
	t.Helper()

	stdout := os.Stdout
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout.log"))
	require.NoError(t, err)
	os.Stdout = file
	t.Cleanup(func() {
		os.Stdout = stdout
		_ = file.Close()
	})

	return file.Name()
}

func TestMaskFields(t *testing.T) {
	const (
		hidden    = `"\*{3}[0-9a-f]*"`
		maskedURL = `"https://host/path\?a=1&access_token=\*{3}\w*"`
	)

	u, err := url.Parse(testURL)
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		field Field
		want  string // regular expression
	}{
		{"string", String("password", testSecret), `"password":` + hidden},
		{"string with URL", String("url", testURL), `"url":` + maskedURL},
		{"byte string", zap.ByteString("token", []byte(testSecret)), `"token":` + hidden},
		{"binary", Any("token", []byte(testSecret)), `"token":"Kioq\w*"`},
		{"stringer", Any("url", u), `"url":` + maskedURL},
		{"map", Any("headers", map[string]string{"Authorization": "Bearer " + testSecret, "X": "<a&b>"}), `"headers":{"Authorization":"Bearer \*{3}\w*","X":"<a&b>"}`},
		{"struct", Any("user", testUser{"bob", testSecret, 5}), `"user":{"name":"bob","password":` + hidden + `,"age":5}`},
		{"list", Any("urls", []string{"a", testURL}), `"urls":\["a",` + maskedURL + `\]`},
		{"object", zap.Dict("user", String("password", testSecret), Int("age", 5)), `"user":{"age":5,"password":` + hidden + `}`},
		{"inline", zap.Inline(zapcore.ObjectMarshalerFunc(func(enc zapcore.ObjectEncoder) error {
			enc.AddString("password", testSecret)
			enc.AddInt("age", 5)
			return nil
		})), `"age":5,"password":` + hidden},
		{"error", Err(errors.New(testURL)), `"error":` + maskedURL},
		{"verbose error", Err(&verboseError{"failed", testURL}), `"error":"failed","errorVerbose":"failedhttps://host/path\?a=1&access_token=\*{3}\w*"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, read := newTestFileLogger(t, true, LevelInfo)

			log.Info("message", tc.field, Int("last", 1))
			log.With(tc.field).Info("message", Int("last", 1))

			lines := strings.Split(strings.TrimSpace(read()), "\n")
			require.Len(t, lines, 2)
			for _, line := range lines {
				assert.True(t, json.Valid([]byte(line)), line)
				assert.NotContains(t, line, testSecret)
				assert.Regexp(t, tc.want+`.*,"last":1}$`, line)
			}
		})
	}
}

func TestMaskKeepsOtherFields(t *testing.T) {
	var (
		now      = time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
		nilError *verboseError
	)

	fields := []Field{
		Int("int", 7), zap.Uint64("uint64", 1<<63), Float64("float", 1.5), zap.Bool("bool", true), zap.Complex128("complex", 1+2i),
		Duration("duration", 1500*time.Millisecond), zap.Time("time", now), zap.Skip(),
		String("string", "a <b> & \"c\"\n\\"), zap.ByteString("bytes", []byte("a\xffb")), zap.Binary("binary", []byte{0, 255}),
		Any("nil", nil), Any("nil map", map[string]any(nil)), Any("url", &url.URL{Host: "host"}),
		Err(nil), zap.NamedError("nil error", nilError), zap.NamedError("verbose", &verboseError{"a", " b"}), Err(io.EOF),
		Any("map", map[string]any{"b": 1e21, "a": "<x>&\\u0026", "c": []any{1, "d", nil, now, map[string]any{}}}),
		Any("struct", testUser{Name: "bob"}), Any("raw", json.RawMessage(`{"b": 1.50, "a": 123456789012345678901234567890}`)),
		Namespace("context"), String("inner", "a"), Namespace("deeper"), Int("last", 1),
	}

	for _, json := range []bool{true, false} {
		t.Run(fmt.Sprintf("json %t", json), func(t *testing.T) {
			log, read := newTestFileLogger(t, json, LevelInfo)
			entry := zapcore.Entry{Time: now, Message: "message", Caller: zapcore.NewEntryCaller(0, "file.go", 1, true), Stack: "stack"}
			core := log.zap.Core().(*maskCore)

			require.NoError(t, core.Core.Write(entry, fields))
			require.NoError(t, core.Write(entry, fields))
			require.NoError(t, core.Core.With(fields).Write(entry, fields))
			require.NoError(t, core.With(fields).Write(entry, fields))

			lines := strings.SplitAfter(read(), "stack")
			if json {
				lines = strings.SplitAfter(read(), "\n")
			}
			require.Len(t, lines, 5)
			assert.Equal(t, strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1]))
			assert.Equal(t, strings.TrimSpace(lines[2]), strings.TrimSpace(lines[3]))
		})
	}
}

// Outputs other than JSON get maps and lists, and the type of an error.
func TestMaskForExport(t *testing.T) {
	fields := maskFields(&redact.Scope{}, []Field{
		Any("value", map[string]any{"id": 1 << 60, "rate": 1.5, "token": "short", "list": []any{1, "a", true, nil}}),
		Err(&url.Error{Op: "Get", URL: testURL, Err: io.EOF}),
	})

	enc := zapcore.NewMapObjectEncoder()
	fields[0].AddTo(enc)
	assert.Equal(t, map[string]any{
		"value": map[string]any{"id": int64(1 << 60), "rate": 1.5, "token": "***", "list": []any{int64(1), "a", true, nil}},
	}, enc.Fields)

	require.Equal(t, zapcore.ErrorType, fields[1].Type)
	assert.Equal(t, "*url.Error", fields[1].Interface.(maskedError).ErrorType())
}

func TestOutputsWithDifferentLevels(t *testing.T) {
	console := redirectStdout(t)
	config := &LoggerConfiguration{
		EnableConsole: true,
		ConsoleLevel:  LevelInfo,
		EnableFile:    true,
		FileLevel:     LevelDebug,
		FileLocation:  filepath.Join(t.TempDir(), "file.log"),
	}
	log := NewLogger(config)
	child := log.With(String("password", testSecret))

	child.Debug("first debug")
	child.Info("first info")

	config.ConsoleLevel, config.FileLevel = LevelDebug, LevelError
	log.ChangeLevels(config)
	child.Debug("second debug")
	child.Error("second error")

	log.SetConsoleLevel(LevelError)
	child.Info("third info")

	for path, want := range map[string][]string{
		console:             {"first info", "second debug", "second error"},
		config.FileLocation: {"first debug", "first info", "second error"},
	} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), testSecret)

		var got []string
		for line := range strings.Lines(string(data)) {
			columns := strings.Split(line, "\t")
			assert.Regexp(t, `/mask_test\.go:\d+$`, columns[2])
			got = append(got, columns[3])
		}
		assert.Equal(t, want, got)
	}
}

func TestHide(t *testing.T) {
	const value = "qwerty12"

	log, read := newTestFileLogger(t, true, LevelInfo)
	saved := []LogFunc{Debug, Info, Warn, Error, Critical}
	defer func() {
		globalLogger = nil
		Debug, Info, Warn, Error, Critical = saved[0], saved[1], saved[2], saved[3], saved[4]
	}()
	InitGlobalLogger(log)

	parent := log.With(Int("call", 1))
	before := parent.With()
	require.True(t, parent.Hide(redact.ClassSecret, value))
	require.False(t, parent.Hide(redact.ClassSecret, "abc"))
	after := parent.With(String("with", value))
	sibling := log.With(Int("call", 2))

	for _, tc := range []struct {
		name string
		log  *Logger
		want bool
	}{
		{"this logger", parent, true},
		{"child made before", before, true},
		{"child made after", after, true},
		{"parent", log, false},
		{"sibling", sibling, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := len(read())
			tc.log.Info("pin "+value, String("field", value), Any("list", []string{value}))
			assert.Equal(t, tc.want, !strings.Contains(read()[start:], value))
			assert.Equal(t, tc.want, tc.log.Hides("pin "+value))
		})
	}

	require.True(t, GlobalLogger().Hide(redact.ClassSecret, value))
	start := len(read())
	Info("pin " + value)
	sibling.Error("pin " + value)
	assert.Equal(t, 2, strings.Count(read()[start:], "pin ***"))
}

func TestMaskEveryWayToWrite(t *testing.T) {
	log, read := newTestFileLogger(t, true, LevelDebug)
	log.Hide(redact.ClassSecret, "qwerty12")

	std := log.StdLog(String("password", testSecret))
	handler := slog.New(NewSlogHandler(log)).WithGroup("g").With("password", testSecret)

	const text = testURL + " qwerty12"
	log.Debug(text)
	log.Info(text)
	log.Warn(text)
	log.Error(text)
	log.Critical(text)
	log.Err(errors.New(text))
	std.Print("[DEBUG]" + text)
	std.Print("[ERROR]" + text)
	handler.Info(text, "url", text, "err", errors.New(text), slog.Group("in", "headers", map[string]string{"cookie": testSecret}))

	out := read()
	assert.Equal(t, 9, strings.Count(out, "\n"))
	assert.NotContains(t, out, testSecret)
	assert.NotContains(t, out, "qwerty12")
	assert.Equal(t, 2, strings.Count(out, `"level":"DEBUG"`))
	assert.Equal(t, 4, strings.Count(out, `"level":"ERROR"`))
	assert.Equal(t, 2, strings.Count(out, `,"password":"***`))
	assert.Regexp(t, `"g.password":"\*{3}\w*","g.url":"https.*","g.err":"https.*","g.in.headers":{"cookie":"\*{3}\w*"}}`, out)
}

func TestMaskBeforeInitialized(t *testing.T) {
	path := redirectStdout(t)
	defaultLog(LevelInfo, testURL, String("password", testSecret), Err(errors.New(testURL)), Any("map", map[string]any{"token": testSecret}), Int("n", 7))

	out, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, json.Valid(out), string(out))
	assert.NotContains(t, string(out), testSecret)
	assert.Contains(t, string(out), `{"Key":"n","Type":11,"Integer":7,"String":"","Interface":null}`)
}

func TestHideConcurrently(t *testing.T) {
	log, read := newTestFileLogger(t, true, LevelInfo)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			value := fmt.Sprintf("hidden-value-%d", i)
			child := log.With(Int("i", i))
			for range 50 {
				child.Hide(redact.ClassSecret, value)
				child.With(String("with", value)).Info(value, Any("list", []string{value}))
				log.Info("message")
			}
		})
	}
	wg.Wait()

	out := read()
	assert.Equal(t, 800, strings.Count(out, "\n"))
	assert.NotContains(t, out, "hidden-value")
}

func BenchmarkLogger(b *testing.B) {
	headers := map[string]string{"Authorization": "Bearer " + testSecret, "Accept": "*/*", "Host": "example.com", "User-Agent": "test"}
	line := []Field{String("call_id", "7d3c5a9e"), Int("schema_id", 5), String("status", "active"), Duration("took", time.Second)}

	for _, bc := range []struct {
		name   string
		level  string
		hidden int
		fields []Field
	}{
		{"line", LevelInfo, 0, line},
		{"disabled level", LevelError, 0, line},
		{"error with URL", LevelInfo, 0, []Field{Err(errors.New("get " + testURL))}},
		{"map of headers", LevelInfo, 0, []Field{Any("headers", headers)}},
		{"line with 10 hidden values", LevelInfo, 10, line},
	} {
		core := zapcore.NewCore(makeEncoder(true), zapcore.AddSync(io.Discard), getZapLevel(bc.level))
		scope := &redact.Scope{}
		for i := range bc.hidden {
			scope.Hide(redact.ClassSecret, fmt.Sprintf("hidden-value-%d", i))
		}

		b.Run(bc.name+"/plain", func(b *testing.B) { benchmarkInfo(b, core, bc.fields) })
		b.Run(bc.name+"/masked", func(b *testing.B) { benchmarkInfo(b, &maskCore{Core: core, scope: scope}, bc.fields) })
	}
}

func benchmarkInfo(b *testing.B, core zapcore.Core, fields []Field) {
	log := &Logger{zap: zap.New(core, zap.AddCallerSkip(1), zap.AddCaller())}
	b.ReportAllocs()
	for b.Loop() {
		log.Info("call is connected to the agent", fields...)
	}
}

/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright 2017 Red Hat, Inc.
 *
 */

package log

import (
	"bytes"
	"encoding/json"
	"errors"
	goflag "flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/buffer"
	"go.uber.org/zap/zapcore"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
)

const (
	libvirtTimestampFormat = "2006-01-02 15:04:05.999-0700"
	logTimestampFormat     = "2006-01-02T15:04:05.000000Z"
)

type LogLevel int32

const (
	INFO LogLevel = iota
	WARNING
	ERROR
	FATAL
)

var LogLevelNames = map[LogLevel]string{
	INFO:    "info",
	WARNING: "warning",
	ERROR:   "error",
	FATAL:   "fatal",
}

var (
	lock           sync.Mutex
	jsonBufferPool = buffer.NewPool()
)

type LoggableObject interface {
	metav1.ObjectMetaAccessor
	k8sruntime.Object
}

// Deprecated: Use Logr() / logr.Logger directly for new code.
type FilteredVerbosityLogger struct {
	filteredLogger FilteredLogger
}

// Deprecated: Use Logr() / logr.Logger directly for new code.
type FilteredLogger struct {
	logger                logr.Logger
	zapLogger             *zap.Logger
	atomicLevel           zap.AtomicLevel
	component             string
	filterLevel           LogLevel
	currentLogLevel       LogLevel
	verbosityLevel        int
	currentVerbosityLevel int
	err                   error
}

var Log = DefaultLogger()

var logFlags = goflag.NewFlagSet("kubevirt-log", goflag.ContinueOnError)

func init() {
	// "the practical default level is V(2)"
	// see https://github.com/kubernetes/community/blob/master/contributors/devel/logging.md
	logFlags.IntVar(&defaultVerbosity, "v", 2, "log level for V logs")
}

// VerbosityFlag returns the "-v" verbosity flag for bridging into
// other flag sets (e.g. pflag). The flag is owned by a package-
// internal FlagSet so that importing this package never registers
// flags on flag.CommandLine and therefore cannot conflict with
// other packages that register a "-v" flag there.
//
// Example:
//
//	pflag.CommandLine.AddGoFlag(log.VerbosityFlag())
func VerbosityFlag() *goflag.Flag {
	f := logFlags.Lookup("v")
	if f == nil {
		panic("kubevirt.io/client-go/log: verbosity flag \"v\" not registered on internal FlagSet")
	}
	return f
}

func InitializeLogging(comp string) {
	defaultComponent = comp
	Log = DefaultLogger()
	goflag.CommandLine.Set("component", comp)
	goflag.CommandLine.Set("logtostderr", "true")
	redirectStdLog(Log)
}

func redirectStdLog(l *FilteredLogger) {
	if l != nil && l.zapLogger != nil {
		zap.RedirectStdLog(l.zapLogger.With(zap.String("component", l.component)))
	}
}

func newJSONEncoderConfig() zapcore.EncoderConfig {
	return zapcore.EncoderConfig{
		MessageKey:    "msg",
		LevelKey:      "level",
		TimeKey:       "timestamp",
		NameKey:       zapcore.OmitKey,
		CallerKey:     "pos",
		FunctionKey:   zapcore.OmitKey,
		StacktraceKey: zapcore.OmitKey,
		LineEnding:    zapcore.DefaultLineEnding,
		EncodeLevel: func(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
			switch {
			case l >= zapcore.FatalLevel:
				enc.AppendString(LogLevelNames[FATAL])
			case l >= zapcore.ErrorLevel:
				enc.AppendString(LogLevelNames[ERROR])
			case l >= zapcore.WarnLevel:
				enc.AppendString(LogLevelNames[WARNING])
			default:
				enc.AppendString(LogLevelNames[INFO])
			}
		},
		EncodeTime: func(t time.Time, enc zapcore.PrimitiveArrayEncoder) {
			enc.AppendString(t.UTC().Format(logTimestampFormat))
		},
		EncodeDuration: zapcore.StringDurationEncoder,
		EncodeCaller: func(caller zapcore.EntryCaller, enc zapcore.PrimitiveArrayEncoder) {
			enc.AppendString(fmt.Sprintf("%s:%d", filepath.Base(caller.File), caller.Line))
		},
	}
}

// sortedJSONEncoder wraps zap's JSON encoder and emits top-level keys in
// alphabetical order (matching encoding/json and the legacy go-kit output
// expected by tests/vmlogchecker).
type sortedJSONEncoder struct {
	zapcore.Encoder
}

func (e *sortedJSONEncoder) Clone() zapcore.Encoder {
	return &sortedJSONEncoder{Encoder: e.Encoder.Clone()}
}

func (e *sortedJSONEncoder) EncodeEntry(ent zapcore.Entry, fields []zapcore.Field) (*buffer.Buffer, error) {
	buf, err := e.Encoder.EncodeEntry(ent, fields)
	if err != nil {
		return nil, err
	}
	defer buf.Free()

	raw := bytes.TrimSuffix(buf.Bytes(), []byte(zapcore.DefaultLineEnding))
	var top map[string]json.RawMessage
	if err = json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}

	if ent.Message == "" && !hasFieldKey(fields, "msg") && bytes.Equal(top["msg"], []byte(`""`)) {
		delete(top, "msg")
	}

	encoded, err := json.Marshal(top)
	if err != nil {
		return nil, err
	}

	out := jsonBufferPool.Get()
	_, _ = out.Write(encoded)
	out.AppendString(zapcore.DefaultLineEnding)
	return out, nil
}

func hasFieldKey(fields []zapcore.Field, key string) bool {
	for i := range fields {
		if fields[i].Key == key {
			return true
		}
	}
	return false
}

// levelEnablerCore constrains an existing zapcore.Core with an additional
// zapcore.LevelEnabler so SetLogLevel/SetVerbosityLevel control loggers
// supplied via MakeLogger(NewJSONLogger(w)) or SetLogger.
type levelEnablerCore struct {
	zapcore.Core
	enabler zapcore.LevelEnabler
}

func (c *levelEnablerCore) Enabled(lvl zapcore.Level) bool {
	return c.enabler.Enabled(lvl) && c.Core.Enabled(lvl)
}

func (c *levelEnablerCore) With(fields []zapcore.Field) zapcore.Core {
	return &levelEnablerCore{Core: c.Core.With(fields), enabler: c.enabler}
}

func (c *levelEnablerCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return c.Core.Check(ent, ce)
	}
	return ce
}

type noopWriteHook struct{}

func (noopWriteHook) OnWrite(*zapcore.CheckedEntry, []zapcore.Field) {}

func newZapLogger(w io.Writer, level zapcore.LevelEnabler) *zap.Logger {
	if w == nil {
		w = io.Discard
	}
	enc := &sortedJSONEncoder{Encoder: zapcore.NewJSONEncoder(newJSONEncoderConfig())}
	core := zapcore.NewCore(enc, zapcore.AddSync(w), level)
	return zap.New(core, zap.AddCaller(), zap.WithFatalHook(noopWriteHook{}))
}

// NewJSONLogger returns a logr.Logger backed by a zap JSON core configured with
// KubeVirt's log keys ("component", "level", "msg", "pos", "timestamp").
func NewJSONLogger(w io.Writer) logr.Logger {
	return zapr.NewLogger(newZapLogger(w, zap.NewAtomicLevelAt(zapcore.Level(-127))))
}

// Wrap a logr logger in a FilteredLogger. Not cached.
//
// Deprecated: Use Logr() / logr.Logger directly for new code.
func MakeLogger(logger logr.Logger) *FilteredLogger {
	l := &FilteredLogger{
		component:             defaultComponent,
		filterLevel:           INFO,
		currentLogLevel:       INFO,
		verbosityLevel:        defaultVerbosity,
		currentVerbosityLevel: 2,
		atomicLevel:           zap.NewAtomicLevel(),
	}
	l.syncLevel()
	l.SetLogger(logger)
	return l
}

type NullLogger struct{}

func (n NullLogger) Log(params ...interface{}) error { return nil }

var loggers = make(map[string]*FilteredLogger)
var defaultComponent = ""
var defaultVerbosity = 2

func createLogger(component string) {
	lock.Lock()
	defer lock.Unlock()
	if _, ok := loggers[component]; !ok {
		atomicLevel := zap.NewAtomicLevel()
		l := &FilteredLogger{
			component:             component,
			filterLevel:           INFO,
			currentLogLevel:       INFO,
			verbosityLevel:        defaultVerbosity,
			currentVerbosityLevel: 2,
			atomicLevel:           atomicLevel,
		}
		l.syncLevel()
		l.zapLogger = newZapLogger(os.Stderr, atomicLevel)
		l.logger = zapr.NewLogger(l.zapLogger)
		loggers[component] = l
	}
}

func Logger(component string) *FilteredLogger {
	lock.Lock()
	l, ok := loggers[component]
	lock.Unlock()
	if !ok {
		createLogger(component)
		lock.Lock()
		l = loggers[component]
		lock.Unlock()
	}
	return l
}

func DefaultLogger() *FilteredLogger {
	return Logger(defaultComponent)
}

// Logr returns a logr.Logger backed by the same zap core and AtomicLevel.
func (l FilteredLogger) Logr() logr.Logger {
	if l.zapLogger != nil {
		return zapr.NewLogger(l.zapLogger.With(zap.String("component", l.component)))
	}
	return l.logger.WithValues("component", l.component)
}

// SetIOWriter is meant to be used for testing. "log" and "glog" logs are sent to /dev/nil.
// KubeVirt related log messages will be sent to this writer
func (l *FilteredLogger) SetIOWriter(w io.Writer) {
	l.ensureAtomicLevel()
	l.zapLogger = newZapLogger(w, l.atomicLevel)
	l.logger = zapr.NewLogger(l.zapLogger)
	goflag.CommandLine.Set("logtostderr", "false")
	if l == Log {
		redirectStdLog(l)
	}
}

func (l *FilteredLogger) SetLogger(logger logr.Logger) *FilteredLogger {
	l.ensureAtomicLevel()
	if sink := logger.GetSink(); sink != nil {
		if underlier, ok := sink.(zapr.Underlier); ok {
			z := underlier.GetUnderlying().WithOptions(
				zap.AddCallerSkip(-2),
				zap.WithFatalHook(noopWriteHook{}),
				zap.WrapCore(func(c zapcore.Core) zapcore.Core {
					if wrapped, ok := c.(*levelEnablerCore); ok && wrapped.enabler == l.atomicLevel {
						return c
					}
					return &levelEnablerCore{Core: c, enabler: l.atomicLevel}
				}),
			)
			l.zapLogger = z
			l.logger = zapr.NewLogger(z)
			return l
		}
	}
	l.zapLogger = nil
	l.logger = logger
	return l
}

func (l *FilteredLogger) ensureAtomicLevel() {
	if l.atomicLevel == (zap.AtomicLevel{}) {
		l.atomicLevel = zap.NewAtomicLevel()
		l.syncLevel()
	}
}

func (l *FilteredLogger) syncLevel() {
	if l.atomicLevel == (zap.AtomicLevel{}) {
		return
	}
	l.atomicLevel.SetLevel(toZapLevel(l.filterLevel, l.verbosityLevel))
}

func toZapLevel(level LogLevel, verbosity int) zapcore.Level {
	switch level {
	case WARNING:
		return zapcore.WarnLevel
	case ERROR:
		return zapcore.ErrorLevel
	case FATAL:
		return zapcore.FatalLevel
	case INFO:
		fallthrough
	default:
		if verbosity > 127 {
			verbosity = 127
		}
		if verbosity < 0 {
			verbosity = 0
		}
		return zapcore.Level(-verbosity)
	}
}

type LogError struct {
	message string
}

func (e LogError) Error() string {
	return e.message
}

func (l FilteredLogger) msg(msg interface{}) {
	l.logMessage(3, fmt.Sprint(msg))
}

func (l FilteredLogger) msgf(msg string, args ...interface{}) {
	l.logMessage(3, fmt.Sprintf(msg, args...))
}

func (l FilteredLogger) Log(params ...interface{}) error {
	return l.log(2, params...)
}

func (l FilteredLogger) logMessage(skipFrames int, msg string) {
	zapLvl := toZapLevel(l.currentLogLevel, l.currentVerbosityLevel)
	if l.zapLogger != nil {
		if ce := l.zapLogger.WithOptions(zap.AddCallerSkip(skipFrames)).Check(zapLvl, msg); ce != nil {
			fields := make([]zap.Field, 0, 3)
			fields = append(fields, zap.String("component", l.component))
			if l.err != nil {
				fields = append(fields, zap.NamedError("reason", l.err))
			}
			if msg == "" {
				fields = append(fields, zap.String("msg", ""))
			}
			ce.Write(fields...)
		}
		return
	}

	if !l.isEnabled() {
		return
	}
	kvs := l.fallbackBaseFields()
	if l.err != nil {
		kvs = append(kvs, "reason", l.err)
	}
	kvs = append(kvs, "msg", msg)
	l.logger.Info("", kvs...)
}

func (l FilteredLogger) log(skipFrames int, params ...interface{}) error {
	zapLvl := toZapLevel(l.currentLogLevel, l.currentVerbosityLevel)
	if l.zapLogger != nil {
		if ce := l.zapLogger.WithOptions(zap.AddCallerSkip(skipFrames)).Check(zapLvl, ""); ce != nil {
			kv := sanitizeKeyVals(params)
			fields := make([]zap.Field, 0, 2+len(kv)/2)
			fields = append(fields, zap.String("component", l.component))
			if l.err != nil {
				fields = append(fields, zap.NamedError("reason", l.err))
			}
			fields = append(fields, zapFieldsFromKeyVals(kv)...)
			ce.Write(fields...)
		}
		return nil
	}

	if !l.isEnabled() {
		return nil
	}
	kvs := l.fallbackBaseFields()
	if l.err != nil {
		kvs = append(kvs, "reason", l.err)
	}
	kvs = append(kvs, sanitizeKeyVals(params)...)
	l.logger.Info("", kvs...)
	return nil
}

func (l FilteredLogger) isEnabled() bool {
	return l.currentLogLevel >= WARNING || (l.filterLevel == INFO &&
		l.currentLogLevel == l.filterLevel &&
		l.currentVerbosityLevel <= l.verbosityLevel)
}

func (l FilteredLogger) fallbackBaseFields() []interface{} {
	now := time.Now().UTC()
	return []interface{}{
		"level", LogLevelNames[l.currentLogLevel],
		"timestamp", now.Format(logTimestampFormat),
		"component", l.component,
	}
}

func zapFieldsFromKeyVals(kv []interface{}) []zap.Field {
	fields := make([]zap.Field, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		key, _ := kv[i].(string)
		fields = append(fields, zap.Any(key, kv[i+1]))
	}
	return fields
}

// sanitizeKeyVals enforces key-value pair parity on the deprecated
// FilteredLogger methods: an odd trailing key gets a placeholder value and
// non-string keys are stringified, preserving legacy go-kit leniency for
// existing callers.
func sanitizeKeyVals(keyVals []interface{}) []interface{} {
	out := make([]interface{}, len(keyVals), len(keyVals)+1)
	copy(out, keyVals)
	if len(out)%2 != 0 {
		out = append(out, "(MISSING)")
	}
	for i := 0; i < len(out); i += 2 {
		if _, ok := out[i].(string); !ok {
			out[i] = fmt.Sprint(out[i])
		}
	}
	return out
}

func (l FilteredVerbosityLogger) Log(params ...interface{}) error {
	return l.filteredLogger.log(2, params...)
}

func (l FilteredVerbosityLogger) V(level int) *FilteredVerbosityLogger {
	if level >= 0 {
		l.filteredLogger.currentVerbosityLevel = level
	}
	return &l
}

func (l FilteredVerbosityLogger) Info(msg string) {
	l.filteredLogger.Level(INFO).logMessage(2, msg)
}

func (l FilteredVerbosityLogger) Infof(msg string, args ...interface{}) {
	l.filteredLogger.Level(INFO).logMessage(2, fmt.Sprintf(msg, args...))
}

func (l FilteredVerbosityLogger) Object(obj LoggableObject) *FilteredVerbosityLogger {
	l.filteredLogger = *l.filteredLogger.Object(obj)
	return &l
}

func (l FilteredVerbosityLogger) Reason(err error) *FilteredVerbosityLogger {
	l.filteredLogger.err = err
	return &l
}

func (l FilteredVerbosityLogger) Verbosity(level int) bool {
	return l.filteredLogger.Verbosity(level)
}

func (l FilteredLogger) Object(obj LoggableObject) *FilteredLogger {
	name := obj.GetObjectMeta().GetName()
	namespace := obj.GetObjectMeta().GetNamespace()
	uid := obj.GetObjectMeta().GetUID()
	kind := obj.GetObjectKind().GroupVersionKind().Kind

	logParams := make([]interface{}, 0, 8)
	if namespace != "" {
		logParams = append(logParams, "namespace", namespace)
	}
	logParams = append(logParams, "name", name, "kind", kind, "uid", uid)

	l.with(logParams...)
	return &l
}

func (l FilteredLogger) With(obj ...interface{}) *FilteredLogger {
	return l.with(obj...)
}

func (l *FilteredLogger) with(obj ...interface{}) *FilteredLogger {
	kv := sanitizeKeyVals(obj)
	if l.zapLogger != nil {
		l.zapLogger = l.zapLogger.With(zapFieldsFromKeyVals(kv)...)
		l.logger = zapr.NewLogger(l.zapLogger)
	} else {
		l.logger = l.logger.WithValues(kv...)
	}
	return l
}

func (l *FilteredLogger) SetLogLevel(filterLevel LogLevel) error {
	if (filterLevel >= INFO) && (filterLevel <= FATAL) {
		l.filterLevel = filterLevel
		l.syncLevel()
		return nil
	}
	return fmt.Errorf("Log level %d does not exist", filterLevel)
}

func (l *FilteredLogger) SetVerbosityLevel(level int) error {
	if level >= 0 {
		l.verbosityLevel = level
		l.syncLevel()
		return nil
	}
	return errors.New("Verbosity setting must not be negative")
}

// It would be consistent to return an error from this function, but
// a multi-value function would break the primary use case: log.V(2).Info()....
func (l FilteredLogger) V(level int) *FilteredVerbosityLogger {
	if level >= 0 {
		l.currentVerbosityLevel = level
	}
	return &FilteredVerbosityLogger{
		filteredLogger: l,
	}
}

func (l FilteredLogger) Verbosity(level int) bool {
	return l.currentVerbosityLevel >= level
}

func (l FilteredLogger) Reason(err error) *FilteredLogger {
	l.err = err
	return &l
}

func (l FilteredLogger) Level(level LogLevel) *FilteredLogger {
	l.currentLogLevel = level
	return &l
}

func (l FilteredLogger) Info(msg string) {
	l.Level(INFO).msg(msg)
}

func (l FilteredLogger) Infof(msg string, args ...interface{}) {
	l.Level(INFO).msgf(msg, args...)
}

func (l FilteredLogger) Warning(msg string) {
	l.Level(WARNING).msg(msg)
}

func (l FilteredLogger) Warningf(msg string, args ...interface{}) {
	l.Level(WARNING).msgf(msg, args...)
}

func (l FilteredLogger) Error(msg string) {
	l.Level(ERROR).msg(msg)
}

func (l FilteredLogger) Errorf(msg string, args ...interface{}) {
	l.Level(ERROR).msgf(msg, args...)
}

func (l FilteredLogger) Critical(msg string) {
	l.Level(FATAL).msg(msg)
	panic(msg)
}

func (l FilteredLogger) Criticalf(msg string, args ...interface{}) {
	l.Level(FATAL).msgf(msg, args...)
}

type fixedClock time.Time

func (c fixedClock) Now() time.Time                         { return time.Time(c) }
func (c fixedClock) NewTicker(d time.Duration) *time.Ticker { return time.NewTicker(d) }

func logExternalEntry(logger *FilteredLogger, lvl zapcore.Level, ts time.Time, msg string, fields ...zap.Field) {
	if logger.zapLogger != nil {
		z := logger.zapLogger.WithOptions(zap.WithCaller(false), zap.WithClock(fixedClock(ts)))
		if ce := z.Check(lvl, msg); ce != nil {
			all := make([]zap.Field, 0, len(fields)+1)
			all = append(all, zap.String("component", logger.component))
			all = append(all, fields...)
			ce.Write(all...)
		}
		return
	}

	kvs := make([]interface{}, 0, 8+len(fields)*2)
	kvs = append(kvs,
		"level", lvl.String(),
		"timestamp", ts.UTC().Format(logTimestampFormat),
		"component", logger.component,
		"msg", msg,
	)
	for _, f := range fields {
		kvs = append(kvs, f.Key, f.String)
	}
	logger.logger.Info("", kvs...)
}

func LogLibvirtLogLine(logger *FilteredLogger, line string) {
	if len(strings.TrimSpace(line)) == 0 {
		return
	}

	logRawLine := func() {
		logExternalEntry(logger, zapcore.InfoLevel, time.Now().UTC(), line, zap.String("subcomponent", "libvirt"))
	}

	fragments := strings.SplitN(line, ": ", 5)
	if len(fragments) < 4 {
		logRawLine()
		return
	}

	thread := strings.TrimSpace(fragments[1])
	if _, err := strconv.Atoi(thread); err != nil {
		logRawLine()
		return
	}
	severity := strings.ToLower(strings.TrimSpace(fragments[2]))
	var zapLvl zapcore.Level
	switch severity {
	case "debug", "info":
		zapLvl = zapcore.InfoLevel
	case "warning":
		zapLvl = zapcore.WarnLevel
	case "error":
		zapLvl = zapcore.ErrorLevel
	default:
		logRawLine()
		return
	}

	t, err := time.Parse(libvirtTimestampFormat, strings.TrimSpace(fragments[0]))
	if err != nil {
		logRawLine()
		return
	}
	pos := strings.TrimSpace(fragments[3])
	msg := pos
	if len(fragments) == 5 {
		msg = strings.TrimSpace(fragments[4])
	}

	//TODO: implement proper behavior for unsupported GA commands
	// by either considering the GA version as unsupported or just don't
	// send commands which not supported
	if strings.Contains(msg, "unable to execute QEMU agent command") {
		if logger.verbosityLevel < 4 {
			return
		}

		zapLvl = zapcore.WarnLevel
	}

	// check if we really got a position
	isPos := false
	if len(fragments) == 5 {
		if split := strings.Split(pos, ":"); len(split) == 2 {
			if _, err := strconv.Atoi(split[1]); err == nil {
				isPos = true
			}
		}
	}

	if !isPos {
		if len(fragments) == 5 {
			msg = strings.TrimSpace(fragments[3] + ": " + fragments[4])
		}
		logExternalEntry(logger, zapLvl, t, msg,
			zap.String("subcomponent", "libvirt"),
			zap.String("thread", thread),
		)
	} else {
		logExternalEntry(logger, zapLvl, t, msg,
			zap.String("pos", pos),
			zap.String("subcomponent", "libvirt"),
			zap.String("thread", thread),
		)
	}
}

var qemuLogLines = ""

func LogQemuLogLine(logger *FilteredLogger, line string) {
	if len(strings.TrimSpace(line)) == 0 {
		return
	}

	// Concat break lines to have full command in one log message
	if strings.HasSuffix(line, "\\") {
		qemuLogLines += line
		return
	}

	if len(qemuLogLines) > 0 {
		line = qemuLogLines + line
		qemuLogLines = ""
	}

	logExternalEntry(logger, zapcore.InfoLevel, time.Now(), line, zap.String("subcomponent", "qemu"))
}

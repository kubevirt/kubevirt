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
	stdlog "log"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	v12 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"
)

func assert(t *testing.T, condition bool, failMessage string) {
	t.Helper()
	if !condition {
		_, filePath, lineNumber, _ := runtime.Caller(1)
		fileName := filepath.Base(filePath)
		t.Fatalf("[%s:%d] %s", fileName, lineNumber, failMessage)
	}
}

func newTestLogger() (*FilteredLogger, *bytes.Buffer) {
	defaultComponent = "test"
	var buf bytes.Buffer
	l := MakeLogger(NewJSONLogger(&buf))
	return l, &buf
}

func parseLogEntries(t *testing.T, buf *bytes.Buffer) []map[string]interface{} {
	t.Helper()
	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	entries := make([]map[string]interface{}, 0, len(lines))
	for _, line := range lines {
		var entry map[string]interface{}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("failed to unmarshal log line %q: %v", line, err)
		}
		entries = append(entries, entry)
	}
	return entries
}

func TestDefaultLogLevels(t *testing.T) {
	log, buf := newTestLogger()
	log.Log("default level message")
	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "default loglevel should have been info")
	assert(t, entries[0]["level"] == LogLevelNames[INFO], "default loglevel should have been info")
}

func TestBadLevel(t *testing.T) {
	defaultComponent = "test"
	l := Logger("test")
	err := l.SetLogLevel(10)
	assert(t, err != nil, "Allowed to set illegal log level")
	assert(t, l.filterLevel != 10, "Allowed to set illegal log level")
}

func TestGoodLevel(t *testing.T) {
	defaultComponent = "test"
	l := Logger("test")
	err := l.SetLogLevel(INFO)
	assert(t, err == nil, "Unable to set log level")
}

func TestComponent(t *testing.T) {
	log, buf := newTestLogger()
	log.Log("foo", "bar")

	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "Expected 1 log line")

	entry := entries[0]
	assert(t, entry["timestamp"] != "", "Logged line is not expected format")
	assert(t, entry["component"] == "test", "Component was not logged")
	assert(t, entry["foo"] == "bar", "Logged field was not preserved")
	_, hasMsg := entry["msg"]
	assert(t, !hasMsg, "Log(key, val) without msg must not emit an empty msg field")
}

func TestWith(t *testing.T) {
	log, buf := newTestLogger()

	log.With("arg1", "val1").Log("foo1", "bar1")
	log.With("arg2", "val2").Log("foo2", "bar2")

	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 2, "Expected 2 log lines")

	assert(t, entries[0]["arg1"] == "val1", "Custom With() field was not logged")
	assert(t, entries[0]["foo1"] == "bar1", "First Log() field was not logged")
	_, leaked := entries[0]["arg2"]
	assert(t, !leaked, "Second With() leaked into first logger")

	assert(t, entries[1]["arg2"] == "val2", "Custom With() was not logged")
	assert(t, entries[1]["foo2"] == "bar2", "Second Log() field was not logged")
	_, leaked = entries[1]["arg1"]
	assert(t, !leaked, "First With() leaked into second logger")
}

func TestWithOddArguments(t *testing.T) {
	log, buf := newTestLogger()

	log.With("oddKey").Log("msg", "hello")

	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "Expected 1 log line")

	entry := entries[0]
	assert(t, entry["oddKey"] == "(MISSING)", "Odd With() key should get placeholder value")
	assert(t, entry["msg"] == "hello", "Message value must not be shifted")
}

func TestWithNonStringSlice(t *testing.T) {
	log, buf := newTestLogger()

	params := []string{"name", "node-1"}
	log.With(params).Error("node check failed")

	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "Expected 1 log line")
	assert(t, entries[0]["msg"] == "node check failed", "Message must still be logged")
	assert(t, entries[0][fmt.Sprint(params)] == "(MISSING)", "Non-string slice key should be stringified without panic")
}

func TestInfoCutoff(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(WARNING); err != nil {
		t.Fatal(err)
	}
	assert(t, log.filterLevel == WARNING, "Unable to set log level")

	log = log.Level(INFO)
	log.Log("This is an info message")
	assert(t, buf.Len() == 0, "Info log entry should not have been recorded")

	log = log.Level(WARNING)
	log.Log("This is a warning message")
	assert(t, len(parseLogEntries(t, buf)) == 1, "Warning log entry should have been recorded")
}

func TestVerbosity(t *testing.T) {
	log, buf := newTestLogger()

	assert(t, log.verbosityLevel == 2, "Default verbosity should be 2")

	if err := log.SetVerbosityLevel(3); err != nil {
		t.Fatal("Unexpected error setting verbosity")
	}
	log.Log("this is a verbosity level 2 message")
	assert(t, len(parseLogEntries(t, buf)) == 1, "Log entry (V=2) should have been recorded")

	buf.Reset()
	vLog := log.V(4)
	vLog.Log("This is a verbosity level 4 message")
	assert(t, buf.Len() == 0, "Log entry (V=4) should not have been recorded")

	// this call should be ignored. repeat last test to prove it
	buf.Reset()
	vLog = vLog.V(-1)
	vLog.Log("This is a verbosity level 4 message")
	assert(t, buf.Len() == 0, "Log entry (V=4) should not have been recorded")

	buf.Reset()
	vLog.V(3).Log("This is a verbosity level 3 message")
	assert(t, len(parseLogEntries(t, buf)) == 1, "Log entry (V=3) should have been recorded")

	// once again, this call should do nothing.
	buf.Reset()
	vLog = vLog.V(-1)
	vLog.Log("This is a verbosity level 4 message")
	assert(t, buf.Len() == 0, "Log entry (V=4) should not have been recorded")
}

func TestNegativeVerbosity(t *testing.T) {
	log, _ := newTestLogger()
	err := log.SetVerbosityLevel(-1)
	assert(t, err != nil, "Requesting a negative verbosity should not have been allowed")
}

func TestCachedLoggers(t *testing.T) {
	defaultComponent = "test"
	var buf bytes.Buffer
	log := Logger("test")
	log.SetLogger(NewJSONLogger(&buf))

	// set a value on this log class
	if err := log.SetLogLevel(ERROR); err != nil {
		t.Fatal(err)
	}
	// obtain a new filtered logger and prove it reflects that same log level
	log2 := Logger("test")

	assert(t, log.filterLevel == ERROR, "Log object was not correctly filtered")
	assert(t, log2.filterLevel == ERROR, "Log object was not cached")

	log2.Warning("suppressed")
	assert(t, buf.Len() == 0, "Cached logger must enforce ERROR filterLevel")
	log2.Error("allowed")
	assert(t, len(parseLogEntries(t, &buf)) == 1, "Cached logger must allow ERROR level")

	// Restore cached logger state for subsequent tests.
	_ = log.SetLogLevel(INFO)
	log.SetIOWriter(os.Stderr)
}

func TestWarningCutoff(t *testing.T) {
	log, buf := newTestLogger()

	log.Level(WARNING).Log("message", "test warning message")
	assert(t, len(parseLogEntries(t, buf)) == 1, "Warning level message should have been recorded")

	buf.Reset()
	log.Level(ERROR).Log("error", "test error message")
	assert(t, len(parseLogEntries(t, buf)) == 1, "Error level message should have been recorded")
}

func TestLogConcurrency(t *testing.T) {
	log, _ := newTestLogger()
	// create a new log object from the previous one.
	log2 := log.Level(WARNING)
	assert(t, log.currentLogLevel != log2.currentLogLevel, "log and log2 should not have the same log level")
	assert(t, log.currentLogLevel == INFO, "Calling Level(WARNING) did not create a new log object")
}

func TestInfoMessage(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(INFO); err != nil {
		t.Fatal(err)
	}
	log.Level(INFO).Log("test", "message")
	entry := parseLogEntries(t, buf)[0]
	assert(t, entry["level"] == LogLevelNames[INFO], "Logged line was not info level")
	assert(t, entry["timestamp"] != "", "Logged line is not expected format")
	assert(t, entry["component"] == "test", "Component was not logged")
	assert(t, entry["test"] == "message", "Payload was not logged")
}

func TestWarningMessage(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(WARNING); err != nil {
		t.Fatal(err)
	}
	log.Level(WARNING).Log("test", "message")
	entry := parseLogEntries(t, buf)[0]
	assert(t, entry["level"] == LogLevelNames[WARNING], "Logged line was not warning level")
	assert(t, entry["timestamp"] != "", "Logged line is not expected format")
	assert(t, entry["component"] == "test", "Component was not logged")
}

func TestErrorMessage(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(ERROR); err != nil {
		t.Fatal(err)
	}
	log.Level(ERROR).Log("test", "message")
	entry := parseLogEntries(t, buf)[0]
	assert(t, entry["level"] == LogLevelNames[ERROR], "Logged line was not error level")
	assert(t, entry["timestamp"] != "", "Logged line is not expected format")
	assert(t, entry["component"] == "test", "Component was not logged")
}

func TestCriticalMessage(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(FATAL); err != nil {
		t.Fatal(err)
	}
	log.Level(FATAL).Log("test", "message")
	entry := parseLogEntries(t, buf)[0]
	assert(t, entry["level"] == LogLevelNames[FATAL], "Logged line was not fatal level")
	assert(t, entry["timestamp"] != "", "Logged line is not expected format")
	assert(t, entry["component"] == "test", "Component was not logged")
}

func TestCriticalAndCriticalf(t *testing.T) {
	log, buf := newTestLogger()

	log.Criticalf("fatal %s", "non-exiting")
	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "Criticalf should log without exiting")
	assert(t, entries[0]["level"] == LogLevelNames[FATAL], "Criticalf should log fatal level")
	assert(t, entries[0]["msg"] == "fatal non-exiting", "Criticalf message mismatch")

	buf.Reset()
	var panicked interface{}
	func() {
		defer func() { panicked = recover() }()
		log.Critical("fatal panic")
	}()
	assert(t, panicked == "fatal panic", "Critical must panic with message")
	entries = parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "Critical should log before panicking")
	assert(t, entries[0]["level"] == LogLevelNames[FATAL], "Critical should log fatal level")
	assert(t, entries[0]["msg"] == "fatal panic", "Critical message mismatch")
}

func TestError(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(INFO); err != nil {
		t.Fatal(err)
	}
	err := errors.New("Test error")
	log.Level(ERROR).Log(err)
	assert(t, len(parseLogEntries(t, buf)) == 1, "Error was not logged via .Log()")

	buf.Reset()
	log.msg(err)
	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "Error was not logged via .msg()")
	assert(t, entries[0]["msg"] == "Test error", "Error message mismatch via .msg()")

	buf.Reset()
	// using more than one parameter in format string
	log.msgf("[%d] %s", 1, err)
	assert(t, len(parseLogEntries(t, buf)) == 1, "Error was not logged via .msgf()")

	buf.Reset()
	log.msgf("%s", err)
	assert(t, len(parseLogEntries(t, buf)) == 1, "Error was not logged via .msgf()")
}

func TestMultipleLevels(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(INFO); err != nil {
		t.Fatal(err)
	}
	// change levels more than once
	log.Level(WARNING).Level(INFO).Level(WARNING).msg("test")

	entry := parseLogEntries(t, buf)[0]
	assert(t, entry["level"] == LogLevelNames[WARNING], "Logged line was not of level warning")
	assert(t, entry["timestamp"] != "", "Logged line is not expected format")
	assert(t, entry["pos"] != "", "Logged line was not pos")
	assert(t, entry["component"] == "test", "Component was not logged")
	assert(t, entry["msg"] == "test", "Logged line did not contain message")
}

func TestLogVerbosity(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(INFO); err != nil {
		t.Fatal(err)
	}
	if err := log.SetVerbosityLevel(2); err != nil {
		t.Fatal(err)
	}

	// Filtered Logger
	assert(t, log.Verbosity(2), "Verbosity should match")
	assert(t, log.Verbosity(1), "Actual verbosity is higher")
	assert(t, !log.Verbosity(3), "Verbosity is lower")

	// Filtered Verbosity Logger
	assert(t, log.V(2).Verbosity(2), "Verbosity should match")
	assert(t, log.V(2).Verbosity(1), "Actual verbosity is higher")
	assert(t, !log.V(2).Verbosity(3), "Verbosity is lower")

	_, _, expectedLine, _ := runtime.Caller(0)
	log.V(2).Log("msg", "test")
	entry := parseLogEntries(t, buf)[0]
	wantPos := fmt.Sprintf("log_test.go:%d", expectedLine+1)
	assert(t, entry["pos"] == wantPos, fmt.Sprintf("Expected caller pos %s, got %v", wantPos, entry["pos"]))
}

func TestCallerPosAccuracy(t *testing.T) {
	log, buf := newTestLogger()

	_, _, line1, _ := runtime.Caller(0)
	log.Info("via info")
	_, _, line2, _ := runtime.Caller(0)
	log.V(2).Info("via V.Info")
	_, _, line3, _ := runtime.Caller(0)
	log.Logr().Info("via Logr")

	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 3, "Expected 3 log lines")
	assert(t, entries[0]["pos"] == fmt.Sprintf("log_test.go:%d", line1+1), fmt.Sprintf("Info pos mismatch: %v", entries[0]["pos"]))
	assert(t, entries[1]["pos"] == fmt.Sprintf("log_test.go:%d", line2+1), fmt.Sprintf("V.Info pos mismatch: %v", entries[1]["pos"]))
	assert(t, entries[2]["pos"] == fmt.Sprintf("log_test.go:%d", line3+1), fmt.Sprintf("Logr pos mismatch: %v", entries[2]["pos"]))
}

func TestErrWithMsgf(t *testing.T) {
	log, buf := newTestLogger()
	log.Reason(fmt.Errorf("testerror")).msgf("%s", "test")

	entry := parseLogEntries(t, buf)[0]
	assert(t, entry["reason"] == "testerror", "Logged line did not contain reason")
	assert(t, entry["msg"] == "test", "Logged line did not contain message")
}

func TestObjectLogging(t *testing.T) {
	tests := []struct {
		name      string
		configure func(log *FilteredLogger)
		logFunc   func(log *FilteredLogger, vm *v1.VirtualMachineInstance)
	}{
		{
			name: "simple",
			logFunc: func(log *FilteredLogger, vm *v1.VirtualMachineInstance) {
				log.Object(vm).Log("test", "message")
			},
		},
		{
			name: "change verbosity",
			configure: func(log *FilteredLogger) {
				_ = log.SetVerbosityLevel(6)
			},
			logFunc: func(log *FilteredLogger, vm *v1.VirtualMachineInstance) {
				log.Level(INFO).V(3).Object(vm).Log("test", "message")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log, buf := newTestLogger()
			if err := log.SetLogLevel(INFO); err != nil {
				t.Fatal(err)
			}
			if tc.configure != nil {
				tc.configure(log)
			}

			vm := v1.VirtualMachineInstance{ObjectMeta: v12.ObjectMeta{Namespace: "test", Name: "vm1", UID: "uid-1"}}
			tc.logFunc(log, &vm)

			entry := parseLogEntries(t, buf)[0]
			assert(t, entry["level"] == LogLevelNames[INFO], "Logged line was not of level info")
			assert(t, entry["timestamp"] != "", "Logged line is not expected format")
			assert(t, entry["pos"] != "", "Logged line was not pos")
			assert(t, entry["component"] == "test", "Component was not logged")
			assert(t, entry["namespace"] == "test", "Logged line did not contain object namespace")
			assert(t, entry["name"] == "vm1", "Logged line did not contain object name")
			assert(t, entry["kind"] == "", "Logged line did not contain object kind")
			assert(t, entry["uid"] == "uid-1", "Logged line did not contain UUID")
		})
	}
}

func TestObjectContextLeakage(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(INFO); err != nil {
		t.Fatal(err)
	}
	if err := log.SetVerbosityLevel(0); err != nil {
		t.Fatal(err)
	}

	vm := v1.VirtualMachineInstance{
		ObjectMeta: v12.ObjectMeta{Name: "leak-test"},
	}

	// Simulate logging with verbosity in different orders.
	for range 10 {
		log.V(3).Object(&vm).Info("noop")
		log.Object(&vm).V(3).Info("noop")
	}

	// Ensure the output is empty before the check.
	assert(t, buf.Len() == 0, fmt.Sprintf("Expected no log output during loop, got %q", buf.String()))

	// Ensure object context did not leak into the base logger.
	log.Error("post-check")
	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, fmt.Sprintf("Expected 1 log entry, got %d", len(entries)))
	assert(t, !strings.Contains(buf.String(), "leak-test"), fmt.Sprintf("Unexpected object context on base logger: %s", buf.String()))
}

func TestLogrExposure(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetVerbosityLevel(2); err != nil {
		t.Fatal(err)
	}

	l := log.Logr()
	var _ logr.Logger = l
	l.Info("base info", "k", "v")
	l.V(2).Info("v2 info")
	l.V(3).Info("v3 suppressed")

	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 2, fmt.Sprintf("Expected 2 log lines, got %d", len(entries)))
	assert(t, entries[0]["component"] == "test", "Logr() must carry component")
	assert(t, entries[0]["level"] == "info", "Logr() Info must emit info level")
	assert(t, entries[0]["msg"] == "base info", "Logr() message mismatch")
	assert(t, entries[1]["level"] == "info", "Logr().V(2) must emit info level")
	assert(t, entries[1]["msg"] == "v2 info", "Logr().V(2) message mismatch")

	buf.Reset()
	if err := log.SetVerbosityLevel(3); err != nil {
		t.Fatal(err)
	}
	l.V(3).Info("v3 enabled")
	assert(t, len(parseLogEntries(t, buf)) == 1, "AtomicLevel update must apply to existing Logr() instance")

	buf.Reset()
	if err := log.SetLogLevel(WARNING); err != nil {
		t.Fatal(err)
	}
	l.Info("info suppressed at warning filter")
	assert(t, buf.Len() == 0, "SetLogLevel(WARNING) must suppress Logr().Info")
	l.Error(errors.New("boom"), "err msg")
	entries = parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "SetLogLevel(WARNING) must allow Logr().Error")
	assert(t, entries[0]["level"] == "error", "Logr().Error must emit error level")
}

func TestSortedJSONKeys(t *testing.T) {
	log, buf := newTestLogger()
	log.Error("Error updating cache: empty DomainStats")

	line := strings.TrimSpace(buf.String())
	// tests/vmlogchecker hardcodes alphabetical JSON key order ("level","msg","pos").
	levelIdx := strings.Index(line, `"level":"error"`)
	msgIdx := strings.Index(line, `"msg":"Error updating cache: empty DomainStats"`)
	posIdx := strings.Index(line, `"pos":"log_test.go:`)
	compIdx := strings.Index(line, `"component":"test"`)
	tsIdx := strings.Index(line, `"timestamp":"`)

	assert(t, compIdx >= 0 && levelIdx > compIdx && msgIdx > levelIdx && posIdx > msgIdx && tsIdx > posIdx,
		fmt.Sprintf("JSON keys not in alphabetical order: %s", line))
}

func TestInitializeLoggingStdlibRedirect(t *testing.T) {
	origLog := Log
	origComponent := defaultComponent
	defer func() {
		Log = origLog
		defaultComponent = origComponent
		stdlog.SetOutput(os.Stderr)
		stdlog.SetFlags(stdlog.LstdFlags)
	}()

	InitializeLogging("stdlib-test")
	var buf bytes.Buffer
	Log.SetIOWriter(&buf)

	_, _, expectedLine, _ := runtime.Caller(0)
	stdlog.Printf("hello from stdlib %d", 42)

	entries := parseLogEntries(t, &buf)
	assert(t, len(entries) == 1, fmt.Sprintf("Expected 1 redirected stdlib log line, got %d", len(entries)))
	assert(t, entries[0]["component"] == "stdlib-test", "Redirected stdlib log missing component")
	assert(t, entries[0]["level"] == "info", "Redirected stdlib log should be info level")
	assert(t, entries[0]["msg"] == "hello from stdlib 42", fmt.Sprintf("Unexpected stdlib msg: %v", entries[0]["msg"]))
	assert(t, entries[0]["pos"] == fmt.Sprintf("log_test.go:%d", expectedLine+1), fmt.Sprintf("Unexpected stdlib pos: %v", entries[0]["pos"]))
}

func TestVerbosityFlagDoesNotRegisterOnCommandLine(t *testing.T) {
	goflag.CommandLine.VisitAll(func(f *goflag.Flag) {
		if f.Name == "v" {
			t.Fatal("\"v\" flag must not be registered on flag.CommandLine")
		}
	})
}

func TestVerbosityFlagReturnsNonNil(t *testing.T) {
	f := VerbosityFlag()
	if f == nil {
		t.Fatal("VerbosityFlag() returned nil")
	}
	if f.Name != "v" {
		t.Fatalf("VerbosityFlag() returned flag with name %q, want \"v\"", f.Name)
	}
}

func TestVerbosityFlagSharesDefaultVerbosity(t *testing.T) {
	original := defaultVerbosity
	defer func() { defaultVerbosity = original }()

	f := VerbosityFlag()
	if err := f.Value.Set("5"); err != nil {
		t.Fatalf("Setting verbosity flag value: %v", err)
	}
	assert(t, defaultVerbosity == 5, "VerbosityFlag value must be shared with defaultVerbosity")

	log, _ := newTestLogger()
	assert(t, log.verbosityLevel == 5, "MakeLogger must pick up updated defaultVerbosity")
}

func TestInfofVerbosity(t *testing.T) {
	log, buf := newTestLogger()
	if err := log.SetLogLevel(INFO); err != nil {
		t.Fatal(err)
	}
	if err := log.SetVerbosityLevel(2); err != nil {
		t.Fatal(err)
	}

	log.V(3).Infof("This should not be logged: verbosity %d", 3)
	assert(t, buf.Len() == 0, "V(3).Infof() should not log when verbosity level is 2")

	log.V(2).Infof("This should be logged: verbosity %d", 2)
	entries := parseLogEntries(t, buf)
	assert(t, len(entries) == 1, "V(2).Infof() should log when verbosity level is 2")
	assert(t, entries[0]["level"] == LogLevelNames[INFO], "Logged line was not INFO level")

	warningLog := log.Level(WARNING)
	buf.Reset()
	warningLog.V(3).Infof("This should not be logged: verbosity %d", 3)
	assert(t, buf.Len() == 0, "V(3).Infof() should not log when verbosity level is 2, even after Level(WARNING)")
}

func TestLogLibvirtLogLine(t *testing.T) {
	tests := []struct {
		name string
		line string
		want map[string]string
	}{
		{
			name: "structured libvirt error with source position",
			line: "2018-10-04 09:20:33.702+0000: 38: error : virCommandWait:2600 : child process failed: exit status 1",
			want: map[string]string{
				"level": "error", "timestamp": "2018-10-04T09:20:33.702000Z", "component": "test",
				"subcomponent": "libvirt", "thread": "38", "pos": "virCommandWait:2600",
				"msg": "child process failed: exit status 1",
			},
		},
		{
			name: "structured libvirt warning without source position",
			line: "2018-10-04 09:20:33.702+0000: 38: warning : message part one: part two",
			want: map[string]string{
				"level": "warning", "timestamp": "2018-10-04T09:20:33.702000Z", "component": "test",
				"subcomponent": "libvirt", "thread": "38", "msg": "message part one: part two",
			},
		},
		{
			name: "structured libvirt debug maps to info",
			line: "2018-10-04 09:20:33.702+0000: 38: debug : virCommandWait:2600 : child process started",
			want: map[string]string{
				"level": "info", "timestamp": "2018-10-04T09:20:33.702000Z", "component": "test",
				"subcomponent": "libvirt", "thread": "38", "pos": "virCommandWait:2600",
				"msg": "child process started",
			},
		},
		{
			name: "empty line",
			line: "  \t  ",
		},
		{
			name: "plain stderr line",
			line: "libvirt daemon starting",
			want: map[string]string{
				"level": "info", "component": "test", "subcomponent": "libvirt", "msg": "libvirt daemon starting",
			},
		},
		{
			name: "QEMU line containing several colons",
			line: "2024-06-13T13:45:01.519999Z qemu-kvm: -device virtio-mem-pci: not enough space: currently 0x0 in use: failed",
			want: map[string]string{
				"level": "info", "component": "test", "subcomponent": "libvirt",
				"msg": "2024-06-13T13:45:01.519999Z qemu-kvm: -device virtio-mem-pci: not enough space: currently 0x0 in use: failed",
			},
		},
		{
			name: "GLib process line containing several colons",
			line: "(process:28): GLib-WARNING **: unable to initialize: details: more details",
			want: map[string]string{
				"level": "info", "component": "test", "subcomponent": "libvirt",
				"msg": "(process:28): GLib-WARNING **: unable to initialize: details: more details",
			},
		},
		{
			name: "malformed timestamp in an otherwise structured line",
			line: "not-a-timestamp: 38: error : virCommandWait:2600 : child process failed",
			want: map[string]string{
				"level": "info", "component": "test", "subcomponent": "libvirt",
				"msg": "not-a-timestamp: 38: error : virCommandWait:2600 : child process failed",
			},
		},
		{
			name: "non-numeric libvirt thread",
			line: "2018-10-04 09:20:33.702+0000: worker: error : virCommandWait:2600 : child process failed",
			want: map[string]string{
				"level": "info", "component": "test", "subcomponent": "libvirt",
				"msg": "2018-10-04 09:20:33.702+0000: worker: error : virCommandWait:2600 : child process failed",
			},
		},
		{
			name: "unrecognized libvirt severity",
			line: "2018-10-04 09:20:33.702+0000: 38: notice : virCommandWait:2600 : child process started",
			want: map[string]string{
				"level": "info", "component": "test", "subcomponent": "libvirt",
				"msg": "2018-10-04 09:20:33.702+0000: 38: notice : virCommandWait:2600 : child process started",
			},
		},
		{
			name: "structured libvirt error without source position",
			line: "2018-10-04 09:20:33.702+0000: 38: error : internal error something broke",
			want: map[string]string{
				"level": "error", "timestamp": "2018-10-04T09:20:33.702000Z", "component": "test",
				"subcomponent": "libvirt", "thread": "38", "msg": "internal error something broke",
			},
		},
		{
			name: "incomplete structured line",
			line: "2018-10-04 09:20:33.702+0000: 38: error ",
			want: map[string]string{
				"level": "info", "component": "test", "subcomponent": "libvirt",
				"msg": "2018-10-04 09:20:33.702+0000: 38: error ",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := MakeLogger(NewJSONLogger(&output))
			logger.component = "test"

			LogLibvirtLogLine(logger, tt.line)

			if tt.want == nil {
				if output.Len() != 0 {
					t.Fatalf("expected no log entry, got %q", output.String())
				}
				return
			}

			var got map[string]string
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatalf("expected one JSON log entry, got %q: %v", output.String(), err)
			}
			if _, fixedTimestamp := tt.want["timestamp"]; !fixedTimestamp {
				if _, err := time.Parse(time.RFC3339Nano, got["timestamp"]); err != nil {
					t.Errorf("invalid fallback timestamp %q: %v", got["timestamp"], err)
				}
				delete(got, "timestamp")
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("log entry mismatch:\n got: %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}

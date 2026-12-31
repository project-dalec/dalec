package main

import (
	"bytes"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

func TestConsoleFormatter_FormatResults(t *testing.T) {
	handler := &resultsHandler{}
	defer handler.Cleanup()

	for event := range readTestEvents(t) {
		err := handler.HandleEvent(event)
		assert.NilError(t, err)
	}

	var output bytes.Buffer
	formatter := &consoleFormatter{modName: "mypackage", verbose: false}

	err := formatter.FormatResults(handler.Results(), &output)
	assert.NilError(t, err)

	expected := "::group::some_package.TestGenFail\n" + testEventFailOutput + "::endgroup::\n"
	assert.Equal(t, output.String(), expected)
}

func TestErrorAnnotationFormatter_FormatResults(t *testing.T) {
	handler := &resultsHandler{results: make(map[string]*TestResult)}
	defer handler.Cleanup()

	for event := range readTestEvents(t) {
		err := handler.HandleEvent(event)
		assert.NilError(t, err)
	}

	var output bytes.Buffer
	formatter := &errorAnnotationFormatter{}

	err := formatter.FormatResults(handler.Results(), &output)
	assert.NilError(t, err)

	expected := "::error::" + strings.ReplaceAll(testLogsAnnotation, "\n", "%0A") + "\n"
	assert.Equal(t, output.String(), expected)
}

func TestGetTestOutputLoc(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		file   string
		line   int
	}{
		{prefix: "    file.go:123: some output", file: "file.go", line: 123},
		{prefix: `        C:\code\file.go:17: some output`, file: `C:\code\file.go`, line: 17},
		{prefix: "    ???:1: unknown location"},
		{prefix: "    file.go:0: invalid line"},
		{prefix: "    file.go:999999999999999999999: overflow"},
		{prefix: "    :17: no file"},
		{prefix: "    file.go:17:missing space"},
		{prefix: "not a prefix\n    file.go:17: later line"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			file, line := getTestOutputLoc([]byte(tc.prefix))
			assert.Equal(t, file, tc.file)
			assert.Equal(t, line, tc.line)
		})
	}
}

func TestErrorAnnotationFormatter_LongLines(t *testing.T) {
	handler := &resultsHandler{}
	defer handler.Cleanup()

	// Exercise lines larger than the default scanner limit and preserve an
	// unterminated line and newline escapes across buffer boundaries.
	long := strings.Repeat("x", 70*1024-1)
	for _, event := range []TestEvent{
		{Action: "output", Test: "TestLegacy", Output: long + "\n"},
		{Action: "output", Test: "TestLegacy", Output: "    legacy_test.go:4: " + long},
		{Action: "fail", Test: "TestLegacy"},
		{Action: "output", Test: "TestMarked", OutputType: "error", Output: "    helper.go:4: " + long + "\n"},
		{Action: "output", Test: "TestMarked", OutputType: "error-continue", Output: "        next\n"},
		{Action: "fail", Test: "TestMarked"},
	} {
		assert.NilError(t, handler.HandleEvent(&event))
	}

	var output bytes.Buffer
	formatter := &errorAnnotationFormatter{}
	err := formatter.FormatResults(handler.Results(), &output)
	assert.NilError(t, err)

	expected := "::error::    legacy_test.go:4: " + long + "\n" +
		"::error file=helper.go,line=4::    helper.go:4: " + long + "%0A        next%0A\n"
	assert.Assert(t, output.String() == expected, "large annotations should be preserved exactly")
}

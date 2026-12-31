package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

const (
	testModuleName = "some/module/name"
)

func TestDo(t *testing.T) {
	passGroup := "::group::some_package.TestGenPass\n" + testEventPassOutput + "::endgroup::\n"
	failGroup := "::group::some_package.TestGenFail\n" + testEventFailOutput + "::endgroup::\n"
	timeoutGroup := "::group::some_package.TestGenTimeout\n::warning::Test timed out\n" + testEventTimeoutOutput + "::endgroup::\n"
	skipGroup := "::group::some_package.TestGenSkip\n" + testEventSkipOutput + "::endgroup::\n"

	timeoutAnnotation := strings.TrimPrefix(testEventTimeoutOutput, "=== RUN   TestGenTimeout\n")
	annotation := "::error::" + strings.ReplaceAll(testLogsAnnotation, "\n", "%0A") + "\n" +
		"::error::" + strings.ReplaceAll(timeoutAnnotation, "\n", "%0A") + "\n"

	t.Run("verbose=false", func(t *testing.T) {
		input := strings.NewReader(testEventJSON)
		var output bytes.Buffer

		cfg := config{
			slowThreshold: 200 * time.Millisecond,
			modName:       testModuleName,
			verbose:       false,
			stream:        false,
		}

		anyFail, err := do(input, &output, cfg)
		assert.NilError(t, err)
		assert.Assert(t, anyFail, "expected anyFail to be true due to failed tests")

		// Non-verbose output should only include the grouped fail events + error annotations
		expected := failGroup + timeoutGroup + annotation
		assert.Equal(t, expected, output.String())
	})

	t.Run("verbose=true", func(t *testing.T) {
		input := strings.NewReader(testEventJSON)
		var output bytes.Buffer

		cfg := config{
			slowThreshold: 200 * time.Millisecond,
			modName:       testModuleName,
			verbose:       true,
			stream:        false,
		}

		anyFail, err := do(input, &output, cfg)
		assert.NilError(t, err)
		assert.Assert(t, anyFail, "expected anyFail to be true due to failed tests")

		// verbose output should include grouped events for all test results + error annotations
		expected := failGroup + passGroup + skipGroup + timeoutGroup + annotation
		assert.Equal(t, output.String(), expected)
	})

	t.Run("stream=true", func(t *testing.T) {
		input := strings.NewReader(testEventJSON)
		var output bytes.Buffer

		cfg := config{
			slowThreshold: 200 * time.Millisecond,
			modName:       testModuleName,
			verbose:       false,
			stream:        true,
		}

		anyFail, err := do(input, &output, cfg)
		assert.NilError(t, err)
		assert.Assert(t, anyFail, "expected anyFail to be true due to failed tests")

		// Stream output should include all the raw events + the grouped fail events + the annotation
		expected := testEventPassOutput + testEventFailOutput + testEventSkipOutput + testEventTimeoutOutput + testEventPackageOutput + failGroup + timeoutGroup + annotation
		assert.Equal(t, output.String(), expected)
	})

	t.Run("summary", func(t *testing.T) {
		dir := t.TempDir()
		f, err := os.CreateTemp(dir, "summary")
		assert.NilError(t, err)
		defer f.Close()

		t.Setenv("GITHUB_STEP_SUMMARY", f.Name())

		input := strings.NewReader(testEventJSON)

		cfg := config{
			slowThreshold: 200 * time.Millisecond,
			modName:       testModuleName,
			verbose:       false,
			stream:        false,
		}

		anyFail, err := do(input, io.Discard, cfg)
		assert.NilError(t, err)
		assert.Assert(t, anyFail, "expected anyFail to be true due to failed tests")

		output, err := os.ReadFile(f.Name())
		assert.NilError(t, err)

		expect := `## Test metrics
**Skipped:** 1 &nbsp;&nbsp;&nbsp;&nbsp; **Failed:** 2 &nbsp;&nbsp;&nbsp;&nbsp; **Total:** 5 &nbsp;&nbsp;&nbsp;&nbsp; **Elapsed:** 0.250s

` + "```" + `
[ min  max] cnt total%  sum (total count: 5)
[0.00 0.00] 4 80.00% 0.00 ................................................................................
[0.25 0.25] 1 20.00% 0.25 ....................
` + "```" + `

## Slow tests

` + "```" + `
some_package: 0.250s
` + "```" + `

`

		assert.Equal(t, string(output), expect)
	})

	t.Run("LogDir", func(t *testing.T) {
		input := strings.NewReader(testEventJSON)
		var output bytes.Buffer

		logDir := t.TempDir()
		cfg := config{
			slowThreshold: 500,
			modName:       "github.com/project-dalec/dalec/cmd/test2json2gha",
			verbose:       false,
			stream:        false,
			logDir:        logDir,
		}

		anyFail, err := do(input, &output, cfg)
		assert.NilError(t, err)
		assert.Assert(t, anyFail, "expected anyFail to be true due to failed tests")

		// Validate that logs are written to the specified directory
		entries, err := os.ReadDir(logDir)
		assert.NilError(t, err)
		assert.Assert(t, len(entries) > 0, "expected log files to be written to the log directory")
	})
}

func TestDoOutputMetadata(t *testing.T) {
	const input = `
{"Action":"start","Package":"example"}
{"Action":"run","Package":"example","Test":"TestErrors"}
{"Action":"output","OutputType":"frame","Package":"example","Test":"TestErrors","Output":"=== RUN   TestErrors\n"}
{"Action":"output","Package":"example","Test":"TestErrors","Output":"    routine_test.go:4: unrelated log\n"}
{"Action":"output","OutputType":"error","Package":"example","Test":"TestErrors","Output":"    checks/helper.go:17: got 50%0A\r\n"}
{"Action":"output","OutputType":"error-continue","Package":"example","Test":"TestErrors","Output":"        other_test.go:99: part of the diff\n"}
{"Action":"output","OutputType":"error-continue","Package":"example","Test":"TestErrors","Output":"        remaining "}
{"Action":"output","OutputType":"error-continue","Package":"example","Test":"TestErrors","Output":"chunk\n"}
{"Action":"output","Package":"example","Test":"TestErrors","Output":"    routine_test.go:7: another log\n"}
{"Action":"output","OutputType":"error","Package":"example","Test":"TestErrors","Output":"    checks/helper.go:17: another error\n"}
{"Action":"output","OutputType":"error","Package":"example","Test":"TestErrors","Output":"    malformed.go:x: no location\n"}
{"Action":"output","OutputType":"error-continue","Package":"example","Test":"TestErrors","Output":"    plausible_test.go:6: not the error prefix\n"}
{"Action":"artifacts","Package":"example","Test":"TestErrors","Path":"artifacts/error.txt"}
{"Action":"output","OutputType":"frame","Package":"example","Test":"TestErrors","Output":"--- FAIL: TestErrors (0.00s)\n"}
{"Action":"output","Package":"example","Test":"TestErrors","Output":"panic: unexpected failure [recovered, repanicked]\n"}
{"Action":"output","Package":"example","Test":"TestErrors","Output":"\ngoroutine 6 [running]:\nexample.TestErrors(0x1)\n\t/example/failure_test.go:25 +0x40\n"}
{"Action":"fail","Package":"example","Test":"TestErrors"}

{"Action":"run","Package":"example","Test":"TestLogThenFail"}
{"Action":"output","OutputType":"frame","Package":"example","Test":"TestLogThenFail","Output":"=== RUN   TestLogThenFail\n"}
{"Action":"output","Package":"example","Test":"TestLogThenFail","Output":"    fallback_test.go:10: assertion failed: want 2, got 1\n"}
{"Action":"output","Package":"example","Test":"TestLogThenFail","Output":"    helper.go:12: unrelated log\n"}
{"Action":"output","OutputType":"frame","Package":"example","Test":"TestLogThenFail","Output":"--- FAIL: TestLogThenFail (0.00s)\n"}
{"Action":"fail","Package":"example","Test":"TestLogThenFail"}

{"Action":"run","Package":"example","Test":"TestSilent"}
{"Action":"output","OutputType":"frame","Package":"example","Test":"TestSilent","Output":"--- FAIL: TestSilent (0.00s)\n"}
{"Action":"fail","Package":"example","Test":"TestSilent"}

{"Action":"run","Package":"example","Test":"TestTimeout"}
{"Action":"output","OutputType":"error","Package":"example","Test":"TestTimeout","Output":"    timeout_te"}
{"Action":"output","OutputType":"error-continue","Package":"example","Test":"TestTimeout","Output":"st.go:11: before timeout\n"}
{"Action":"output","Package":"example","Test":"TestTimeout","Output":"panic: test timed out after 1s\n\trunning tests:\n\t\tTestTimeout (1s)\n"}
{"Action":"fail","Package":"example"}
`

	var output bytes.Buffer
	anyFail, err := do(strings.NewReader(input), &output, config{})
	assert.NilError(t, err)
	assert.Assert(t, anyFail)

	expected := "::error file=checks/helper.go,line=17::    checks/helper.go:17: got 50%250A%0D%0A        other_test.go:99: part of the diff%0A        remaining chunk%0A\n" +
		"::error file=checks/helper.go,line=17::    checks/helper.go:17: another error%0A\n" +
		"::error::    malformed.go:x: no location%0A    plausible_test.go:6: not the error prefix%0A\n" +
		"::error::panic: unexpected failure [recovered, repanicked]%0A%0Agoroutine 6 [running]:%0Aexample.TestErrors(0x1)%0A\t/example/failure_test.go:25 +0x40%0A\n" +
		"::error::    fallback_test.go:10: assertion failed: want 2, got 1%0A\n" +
		"::error::TestSilent\n" +
		"::error file=timeout_test.go,line=11::    timeout_test.go:11: before timeout%0A\n" +
		"::error::panic: test timed out after 1s%0A\trunning tests:%0A\t\tTestTimeout (1s)%0A\n"

	result := output.String()
	end := strings.LastIndex(result, groupFooter)
	assert.Assert(t, end >= 0)
	assert.Equal(t, result[end+len(groupFooter):], expected)
}

package reporting

import (
	"bytes"
	"strings"
)

type testLogger interface {
	Logf(format string, args ...any)
}

type tlogReporter struct {
	test testLogger
}

func (self *tlogReporter) BeginStory(story *StoryReport) {
	if story == nil || story.Test == nil {
		self.test = nil
		return
	}
	logger, ok := story.Test.(testLogger)
	if !ok {
		// The nil assignment is the point of this branch. A reporter instance is
		// reused across stories, so leaving self.test untouched here kept the
		// previous story's *testing.T installed: output for the current story was
		// attributed to a test that had already returned, and Logf on a finished
		// *testing.T panics with "Log in goroutine after Test has completed".
		self.test = nil
		return
	}
	self.test = logger
}

func (self *tlogReporter) Enter(scope *ScopeReport) {
	if self.test == nil || scope == nil {
		return
	}
	self.test.Logf("Convey: %s", scope.Title)
}

func (self *tlogReporter) Report(r *AssertionResult) {
	if self.test == nil || r == nil {
		return
	}
	if r.Error != nil {
		self.test.Logf("ERROR: %v (%s:%d)", r.Error, r.File, r.Line)
		if r.StackTrace != "" {
			self.test.Logf("%s", r.StackTrace)
		}
		return
	}
	if r.Failure != "" {
		self.test.Logf("FAIL: %s (%s:%d)", r.Failure, r.File, r.Line)
		if r.Expected != "" || r.Actual != "" {
			self.test.Logf("expected: %s", r.Expected)
			self.test.Logf("actual:   %s", r.Actual)
		}
		if r.StackTrace != "" {
			self.test.Logf("%s", r.StackTrace)
		}
		return
	}
	if r.Skipped {
		self.test.Logf("SKIP (%s:%d)", r.File, r.Line)
	}
}

func (self *tlogReporter) Exit() {}

func (self *tlogReporter) EndStory() {
	self.test = nil
}

func (self *tlogReporter) Write(content []byte) (written int, err error) {
	if self.test == nil {
		return len(content), nil
	}
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		return len(content), nil
	}
	// Split on "\n" after stripping "\r", so a Windows-authored writer that emits
	// CRLF does not leave a trailing carriage return on every logged line. Those
	// bare CRs are invisible in a terminal but corrupt captured `go test` output
	// and any log scraper reading it.
	normalized := strings.ReplaceAll(string(trimmed), "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		self.test.Logf("%s", line)
	}
	return len(content), nil
}

func NewTLogReporter() *tlogReporter {
	return new(tlogReporter)
}

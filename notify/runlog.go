package notify

import (
	"bytes"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/sirupsen/logrus"
)

const (
	// maxRunLogBytes caps the log attached to the run report.
	maxRunLogBytes = 8 << 20
	// maxShownErrors is how many errors the run report lists.
	maxShownErrors = 20
	// maxErrorLength cuts long error messages, such as a dump tool's whole stderr, in the report.
	maxErrorLength = 500
)

// RunLog is a logrus hook that keeps the log lines of the current backup run, for the run
// report. It keeps nothing between runs.
var RunLog = &runLog{}

type runLog struct {
	mu         sync.Mutex
	active     bool
	buf        bytes.Buffer
	truncated  bool
	errors     []string
	errorCount int
}

func (l *runLog) Levels() []logrus.Level { return logrus.AllLevels }

func (l *runLog) Fire(e *logrus.Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.active {
		return nil
	}
	if e.Level <= logrus.ErrorLevel {
		l.errorCount++
		if len(l.errors) < maxShownErrors {
			l.errors = append(l.errors, e.Time.Format("15:04:05")+"  "+shorten(oneLine(e.Message), maxErrorLength))
		}
	}
	if l.truncated {
		return nil
	}
	line := e.Time.Format("2006-01-02 15:04:05") + "  " + strings.ToUpper(e.Level.String()) + "  " + strings.TrimRight(e.Message, "\r\n") + "\n"
	if l.buf.Len()+len(line) > maxRunLogBytes {
		l.truncated = true
		l.buf.WriteString("... (log truncated: too large to attach in full)\n")
		return nil
	}
	l.buf.WriteString(line)
	return nil
}

func (l *runLog) start() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active = true
	l.buf.Reset()
	l.truncated = false
	l.errors = nil
	l.errorCount = 0
}

// stop ends the run's log and returns it, with the first errors and the count of all.
func (l *runLog) stop() (log []byte, errors []string, errorCount int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active = false
	return bytes.Clone(l.buf.Bytes()), l.errors, l.errorCount
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

package log

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/redact"
)

var (
	logIndex   = 0
	logWrapped bool
	logRWMutex = new(sync.RWMutex)
	logCache   [10000]string
)

func DebugF(format string, args ...interface{}) {
	if !common.Debug {
		return
	}
	format = fmt.Sprintf("[%s] %s", time.Now().In(time.Local).Format(time.DateTime), format)
	logRWMutex.Lock()
	defer logRWMutex.Unlock()
	if logIndex == len(logCache) {
		logIndex = 0
		logWrapped = true
	}
	// The web console exposes logs on the LAN; never keep node secrets here.
	logCache[logIndex] = redact.Text(fmt.Sprintf(format, args...))
	logIndex++
}

func WriteLog(w io.Writer) error {
	logRWMutex.RLock()
	var lines []string
	if logWrapped {
		lines = slices.Clone(logCache[logIndex:])
	}
	lines = append(lines, logCache[:logIndex]...)
	logRWMutex.RUnlock()
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

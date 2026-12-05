package log

import (
	"fmt"
	"io"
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
	defer logRWMutex.RUnlock()
	// Oldest first: after wrapping, the oldest entry is at logIndex.
	if logWrapped {
		for _, line := range logCache[logIndex:] {
			fmt.Fprintln(w, line)
		}
	}
	for _, line := range logCache[:logIndex] {
		fmt.Fprintln(w, line)
	}
	return nil
}

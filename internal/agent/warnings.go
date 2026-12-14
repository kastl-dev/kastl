package agent

import (
	"fmt"
	"sync"
)

// warningList collects non-fatal setup problems reported through the health endpoint.
// It is safe for concurrent use, so background tasks can add warnings after boot.
type warningList struct {
	mx    sync.Mutex
	items []string
}

// add appends a formatted warning.
func (w *warningList) add(format string, args ...any) {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.items = append(w.items, fmt.Sprintf(format, args...))
}

// addAll appends the given warnings.
func (w *warningList) addAll(items []string) {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.items = append(w.items, items...)
}

// snapshot returns a copy of the current warnings.
func (w *warningList) snapshot() []string {
	w.mx.Lock()
	defer w.mx.Unlock()
	return append([]string(nil), w.items...)
}

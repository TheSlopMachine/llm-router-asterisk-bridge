package harness

import (
	"strings"
	"sync"
)

// Tail keeps the last bytes written to it, such as the stderr of a CLI.
type Tail struct {
	mutex  sync.Mutex
	Limit  int
	buffer []byte
}

func (t *Tail) Write(data []byte) (int, error) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.buffer = append(t.buffer, data...)
	if len(t.buffer) > t.Limit {
		t.buffer = t.buffer[len(t.buffer)-t.Limit:]
	}
	return len(data), nil
}

// String returns the kept bytes without surrounding whitespace.
func (t *Tail) String() string {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return strings.TrimSpace(string(t.buffer))
}

// ExitMessage joins a wait error with the kept output.
func (t *Tail) ExitMessage(waitError error) string {
	message := t.String()
	if waitError == nil {
		return message
	}
	if message == "" {
		return waitError.Error()
	}
	return waitError.Error() + ": " + message
}

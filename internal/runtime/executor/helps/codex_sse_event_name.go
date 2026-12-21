package helps

import (
	"bytes"
	"strings"
)

// CodexSSEEventName follows the name of the SSE event a Responses stream is in.
// An SSE event's fields take effect when the event ends (its empty line), so an
// "event: error" line names its event an error whether it comes before or after
// the event's data. The executor reads data as it comes and can end a stream on
// a terminal's data; it consults this to keep an error name from being lost.
type CodexSSEEventName struct {
	name string
}

// Observe takes one line as the scanner delivers it: an "event:" line names the
// current event, and an empty line ends it.
func (n *CodexSSEEventName) Observe(line []byte) {
	line = bytes.TrimRight(line, "\r")
	switch {
	case len(line) == 0:
		n.name = ""
	case bytes.HasPrefix(line, []byte("event:")):
		n.name = strings.TrimSpace(string(line[len("event:"):]))
	}
}

// IsError reports whether the current event is named an error.
func (n *CodexSSEEventName) IsError() bool {
	return IsCodexErrorEventName(n.name)
}

// IsCodexErrorEventName reports whether an SSE event name is one of the
// Responses stream's error names.
func IsCodexErrorEventName(name string) bool {
	switch name {
	case "error", "response.failed", "response.error":
		return true
	}
	return false
}

// CodexLineScanner is the part of a line scanner ReadCodexTerminalEventTail uses.
type CodexLineScanner interface {
	Scan() bool
	Bytes() []byte
}

// ReadCodexTerminalEventTail reads the rest of the event whose data was a
// terminal: up to its empty line, the next data line (an upstream that omits
// the empty line between events), or the end of the stream. It reports whether
// the event was named an error, before its data or in the lines read here.
// Nothing read here is delivered: the stream ends with this event.
func ReadCodexTerminalEventTail(scanner CodexLineScanner, name *CodexSSEEventName) bool {
	if name.IsError() {
		return true
	}
	for scanner.Scan() {
		line := bytes.TrimRight(scanner.Bytes(), "\r")
		if len(line) == 0 || bytes.HasPrefix(line, []byte("data:")) {
			return false
		}
		name.Observe(line)
		if name.IsError() {
			return true
		}
	}
	return false
}

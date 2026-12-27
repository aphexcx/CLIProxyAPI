package helps

import (
	"bytes"
	"io"
	"strings"
)

// CodexSSEEventName follows the name of the SSE event a Responses stream is in.
// An SSE event's fields take effect when the event ends (its empty line), so an
// "event: error" line names its event an error whether it comes before or after
// the event's data, and an event with no data at all is still one. Every Codex
// SSE reader of the executor reads its stream through this, one event at a time.
type CodexSSEEventName struct {
	name string
}

// Observe takes one line as the scanner delivers it: an "event:" line names the
// current event, and an empty line ends it. It reports whether the line ended
// an event named an error, whatever data the event carried (none included).
func (n *CodexSSEEventName) Observe(line []byte) bool {
	line = bytes.TrimRight(line, "\r")
	switch {
	case len(line) == 0:
		ended := n.IsError()
		n.name = ""
		return ended
	case bytes.HasPrefix(line, []byte("event:")):
		n.name = strings.TrimSpace(string(line[len("event:"):]))
	}
	return false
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
	Err() error
}

// ReadCodexTerminalEventTail reads the rest of the event whose data was a
// terminal, before anything commits the terminal: every field up to the
// event's empty line (a data line with no value, which joins the event's data
// as whitespace, included), the next data line that carries a value (an
// upstream that omits the empty line between events), or the end of the stream.
// It reports whether the event was named an error, before its data or in the
// lines read here, and returns the scanner's error when the stream broke during
// the read. Nothing read here is delivered: the stream ends with this event.
// A scanner with a bootstrap budget must have it cleared first.
func ReadCodexTerminalEventTail(scanner CodexLineScanner, name *CodexSSEEventName) (bool, error) {
	if name.IsError() {
		return true, nil
	}
	for scanner.Scan() {
		line := bytes.TrimRight(scanner.Bytes(), "\r")
		if len(line) == 0 {
			return false, nil
		}
		if bytes.HasPrefix(line, []byte("data:")) && len(bytes.TrimSpace(line[len("data:"):])) > 0 {
			return false, nil
		}
		name.Observe(line)
		if name.IsError() {
			return true, nil
		}
	}
	return false, scanner.Err()
}

// CodexBufferedSSEReader reads data, a stream already read whole, and then
// fails with errRead when the read that gave it failed: an event-level reader
// over it meets the break where the stream had it.
func CodexBufferedSSEReader(data []byte, errRead error) io.Reader {
	if errRead == nil {
		return bytes.NewReader(data)
	}
	return io.MultiReader(bytes.NewReader(data), codexFailingReader{err: errRead})
}

type codexFailingReader struct {
	err error
}

func (r codexFailingReader) Read([]byte) (int, error) {
	return 0, r.err
}

package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// An outside credential's upstream is run by someone else: the text of its
// SSE error events must never reach a caller. These helpers find such an
// event in a Claude stream so the executor can drop it; the stream's own
// error, which the conductor replaces with a fixed text, ends the turn instead.

// IsClaudeSSEErrorEvent reports whether one complete Claude SSE event is an
// error event: its event line names "error", or its data is an error.
func IsClaudeSSEErrorEvent(event []byte) bool {
	var data [][]byte
	for _, line := range bytes.Split(event, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if isSSEErrorEventLine(trimmed) {
			return true
		}
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			data = append(data, bytes.TrimSpace(trimmed[len("data:"):]))
		}
	}
	return isSSEErrorData(bytes.Join(data, []byte("\n")))
}

// IsClaudeSSEErrorLine reports whether one line of a Claude SSE stream belongs
// to an error event: an event line naming "error", or a data line holding an
// error.
func IsClaudeSSEErrorLine(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	if isSSEErrorEventLine(trimmed) {
		return true
	}
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return false
	}
	return isSSEErrorData(trimmed[len("data:"):])
}

func isSSEErrorEventLine(trimmed []byte) bool {
	return bytes.HasPrefix(trimmed, []byte("event:")) && bytes.Equal(bytes.TrimSpace(trimmed[len("event:"):]), []byte("error"))
}

func isSSEErrorData(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return false
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	return root.Get("type").String() == "error" || root.Get("error").IsObject()
}

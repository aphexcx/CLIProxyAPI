package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

// switchedOn is the statement of the v8 list about the last switch-on of a seat.
type switchedOn struct {
	At   time.Time `json:"at"`
	Call string    `json:"call"`
}

// entry reads the seat's entry of one of the two lists.
func (h *seatHub) entry(target string) map[string]json.RawMessage {
	h.t.Helper()
	rec := h.call(http.MethodGet, target, "", nil)
	h.must(rec)
	var listing struct {
		Files []map[string]json.RawMessage `json:"files"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &listing); errDecode != nil {
		h.t.Fatal(errDecode)
	}
	for _, file := range listing.Files {
		if string(file["name"]) == fmt.Sprintf("%q", h.seat) {
			return file
		}
	}
	h.t.Fatalf("%s has no entry for the seat", target)
	return nil
}

// switchedOn reads the field, which every v8 entry must have. It is nil for null.
func (h *seatHub) switchedOn() *switchedOn {
	h.t.Helper()
	raw, ok := h.entry("/v8/management/credentials")["switched_on"]
	if !ok {
		h.t.Fatal("the v8 entry has no switched_on field")
	}
	var got *switchedOn
	if errDecode := json.Unmarshal(raw, &got); errDecode != nil {
		h.t.Fatal(errDecode)
	}
	return got
}

func (h *seatHub) requireSwitchedOnBy(call string, notBefore time.Time) {
	h.t.Helper()
	got := h.switchedOn()
	if got == nil {
		h.t.Fatalf("switched_on = null, want the call %q", call)
	}
	if got.Call != call {
		h.t.Fatalf("switched_on.call = %q, want %q", got.Call, call)
	}
	if got.At.Before(notBefore) || got.At.After(time.Now()) {
		h.t.Fatalf("switched_on.at = %v, want a time between %v and now", got.At, notBefore)
	}
}

func (h *seatHub) patch(target, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.call(http.MethodPatch, target, "application/json", strings.NewReader(body))
}

// The list must name the call that switched a paused seat on, whichever road it took.
func TestSwitchOnNamesItsCall(t *testing.T) {
	enabled := strings.TrimSuffix(seatJSON("token-1"), "}") + `,"disabled":false}`
	for name, tc := range map[string]struct {
		call string
		do   func(h *seatHub) *httptest.ResponseRecorder
	}{
		"the page's status PATCH": {"PATCH /v8/management/credentials/status", func(h *seatHub) *httptest.ResponseRecorder {
			return h.patch("/v8/management/credentials/status", fmt.Sprintf(`{"name":%q,"disabled":false}`, h.seat))
		}},
		"the older status PATCH": {"PATCH /v0/management/auth-files/status", func(h *seatHub) *httptest.ResponseRecorder {
			return h.patchStatus(false)
		}},
		"a fields PATCH": {"PATCH /v8/management/credentials/fields", func(h *seatHub) *httptest.ResponseRecorder {
			return h.patch("/v8/management/credentials/fields", fmt.Sprintf(`{"name":%q,"disabled":false}`, h.seat))
		}},
		"an upload": {"POST /v8/management/credentials", func(h *seatHub) *httptest.ResponseRecorder {
			return h.upload(true, false, h.seat, enabled)
		}},
		"an older upload": {"POST /v0/management/auth-files", func(h *seatHub) *httptest.ResponseRecorder {
			return h.upload(false, true, h.seat, enabled)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSeatHub(t)
			if got := h.switchedOn(); got != nil {
				t.Fatalf("switched_on = %+v before any switch, want null", got)
			}
			h.pause()
			if got := h.switchedOn(); got != nil {
				t.Fatalf("switched_on = %+v after a pause, want null", got)
			}
			before := time.Now()
			h.must(tc.do(h))
			h.requireSwitchedOnBy(tc.call, before)
			h.settle()
			h.requireSwitchedOnBy(tc.call, before)
			h.requireServing("after the switch-on")
		})
	}
}

// A file write switches a seat on without any call to the hub, and the list says so.
func TestSwitchOnByAFileWriteNamesNoCall(t *testing.T) {
	h := newSeatHub(t)
	h.pause()
	before := time.Now()
	h.writeFile(true, strings.TrimSuffix(seatJSON("token-1"), "}")+`,"disabled":false}`)
	h.awaitToken("token-1")
	h.requireSwitchedOnBy("", before)

	// A call that comes later did not switch it on.
	h.settle()
	h.must(h.patch("/v8/management/credentials/fields", fmt.Sprintf(`{"name":%q,"note":"a word"}`, h.seat)))
	h.requireSwitchedOnBy("", before)
}

// Only a change from off to on counts, and what follows it does not blur it.
func TestSwitchedOnKeepsTheLastSwitchOn(t *testing.T) {
	h := newSeatHub(t)
	const page = "/v8/management/credentials/status"
	h.must(h.patch(page, fmt.Sprintf(`{"name":%q,"disabled":false}`, h.seat)))
	if got := h.switchedOn(); got != nil {
		t.Fatalf("switched_on = %+v for a seat that was on already, want null", got)
	}
	h.pause()
	h.must(h.patch(page, fmt.Sprintf(`{"name":%q,"disabled":false}`, h.seat)))
	first := h.switchedOn()
	if first == nil {
		t.Fatal("switched_on = null after the switch-on")
	}

	h.must(h.patchStatus(false))
	h.must(h.patch("/v8/management/credentials/fields", fmt.Sprintf(`{"name":%q,"note":"a word"}`, h.seat)))
	h.settle()
	h.pause()
	if got := h.switchedOn(); got == nil || *got != *first {
		t.Fatalf("switched_on = %+v after other changes, want %+v", got, first)
	}
	if _, ok := h.entry("/v0/management/auth-files")["switched_on"]; ok {
		t.Error("the v0 list has the field; its shape is frozen")
	}
}

// The words that a pause tool puts on a seat need nothing new: the note is written to a
// paused seat like to any other, both lists carry it, and it outlives the next start.
func TestNoteOfAPausedSeatIsListed(t *testing.T) {
	const words = "Off: another assistant runs on it. On the owner's word."
	h := newSeatHub(t)
	h.pause()
	h.must(h.patch("/v0/management/auth-files/fields", fmt.Sprintf(`{"name":%q,"note":%q}`, h.seat, words)))
	h.settle()
	h.requirePaused("after the note")
	for when, hub := range map[string]*seatHub{"now": h, "at the next start": startSeatHub(t, h.authDir, h.seat)} {
		for _, target := range []string{"/v0/management/auth-files", "/v8/management/credentials"} {
			if got := string(hub.entry(target)["note"]); got != fmt.Sprintf("%q", words) {
				t.Errorf("%s, %s: note = %s, want %q", when, target, got, words)
			}
		}
		hub.requirePaused(when)
	}
}

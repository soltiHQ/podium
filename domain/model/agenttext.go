package model

import "unicode/utf8"

// MaxAgentTextBytes is the most of the text of an agent's error that the control
// plane keeps as an error, records in an event or logs, before the marker
// CapAgentText ends a cut text with.
const MaxAgentTextBytes = 4 << 10

// agentTextMarker ends a text that CapAgentText cut.
const agentTextMarker = "…"

// CapAgentText returns the text of an agent's error cut to MaxAgentTextBytes on a
// UTF-8 boundary and ended with a marker where it was cut; a text within the limit
// is returned as it is. An agent may answer with as much text as a message or a
// header list holds. It cuts nothing else an agent produces: the archive of
// history keeps the error an agent reports for a run in a record under a bound of
// its own, ExecutionErrorMaxBytes (32 KiB), and refuses a record over it instead
// of cutting it. The cut keeps whole runes of a valid text; it steps back at most
// three bytes to find a boundary, so bytes that are no UTF-8 are cut just below
// the limit.
func CapAgentText(s string) string {
	if len(s) <= MaxAgentTextBytes {
		return s
	}
	cut := MaxAgentTextBytes
	for i := 0; i < utf8.UTFMax && !utf8.RuneStart(s[cut]); i++ {
		cut--
	}
	return s[:cut] + agentTextMarker
}

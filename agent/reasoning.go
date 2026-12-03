package agent

// ReasoningEfforts are the values a server accepts, from most thinking to
// none. An empty string is distinct from all of them: it leaves the server's
// own default alone.
var ReasoningEfforts = []string{"max", "xhigh", "high", "medium", "low", "minimal", ReasoningEffortNone}

// ReasoningEffortNone turns reasoning off where the provider allows it.
const ReasoningEffortNone = "none"

// ValidReasoningEffort reports whether v is one the servers understand.
func ValidReasoningEffort(v string) bool {
	if v == "" {
		return true
	}
	for _, e := range ReasoningEfforts {
		if v == e {
			return true
		}
	}
	return false
}

// SetReasoningEffort changes how much the model thinks, for the calls that
// follow. It reports false for a value no server would accept.
func (c *httpClient) SetReasoningEffort(v string) bool {
	if !ValidReasoningEffort(v) {
		return false
	}
	c.provider.ReasoningEffort = v
	return true
}

// ReasoningEffort is what the next call will ask for.
func (c *httpClient) ReasoningEffort() string { return c.provider.ReasoningEffort }

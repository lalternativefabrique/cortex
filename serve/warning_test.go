package serve

import (
	"errors"
	"testing"
)

func TestWhatTheLoopRecoveredFromDoesNotEndTheTurn(t *testing.T) {
	var got []Event
	sink := &eventSink{emit: func(e Event) { got = append(got, e) }}
	sink.OnError(errors.New("compaction: summarise transcript: model returned no text"))
	if len(got) != 1 || got[0].Kind != "warning" || got[0].Err == "" {
		t.Fatalf("want one warning event carrying the reason, got %+v", got)
	}
}

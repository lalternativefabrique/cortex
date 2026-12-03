package host

import (
	"strings"
	"testing"
)

func TestASkillRunsWithItsOwnEffortAndTemperature(t *testing.T) {
	model, bodies := scriptedModel(t, scriptedReply{text: "ok"})
	cool := 0.3
	srv := start(t, Config{
		Agent:    Agent{Name: "partage"},
		Provider: model,
		Token:    "t",
		Skills:   []Skill{{ID: "write", ReasoningEffort: "low", Temperature: &cool}},
	})
	events := readStream(t, rpc(t, srv.URL, "t", "message/stream", message("write", "ctx-skill-tuning", map[string]any{SkillKey: "write"})))
	if finalState(events) != "completed" {
		t.Fatalf("state = %q", finalState(events))
	}
	if len(*bodies) != 1 || !strings.Contains((*bodies)[0], `"reasoning_effort":"low"`) || !strings.Contains((*bodies)[0], `"temperature":0.3`) {
		t.Errorf("model calls %v: the skill's effort and temperature must reach the model", *bodies)
	}
}

func TestARunsAskedEffortWinsOverItsSkills(t *testing.T) {
	model, bodies := scriptedModel(t, scriptedReply{text: "ok"})
	srv := start(t, Config{
		Agent:    Agent{Name: "partage"},
		Provider: model,
		Token:    "t",
		Skills:   []Skill{{ID: "write", ReasoningEffort: "low"}},
	})
	events := readStream(t, rpc(t, srv.URL, "t", "message/stream", message("write", "ctx-skill-effort", map[string]any{SkillKey: "write", ReasoningEffortKey: "high"})))
	if finalState(events) != "completed" {
		t.Fatalf("state = %q", finalState(events))
	}
	if len(*bodies) != 1 || !strings.Contains((*bodies)[0], `"reasoning_effort":"high"`) {
		t.Errorf("model calls %v: the run's effort must win", *bodies)
	}
}

func TestASkillWithAnUnknownEffortIsRefused(t *testing.T) {
	if _, err := compileSkills([]Skill{{ID: "write", ReasoningEffort: "extreme"}}); err == nil {
		t.Fatal("an unknown reasoning_effort must be refused")
	}
}

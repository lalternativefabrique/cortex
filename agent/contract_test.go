package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func sentBody(t *testing.T, p Provider) map[string]any {
	t.Helper()
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	p.BaseURL = srv.URL
	c, err := NewClient(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), CompletionRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestAContractPutsTheAskedEffortOnTheWireAsTheProviderTakesIt(t *testing.T) {
	vllm := &Contract{Efforts: map[string]map[string]any{
		"none": {"chat_template_kwargs": map[string]any{"enable_thinking": false}},
		"low":  {"chat_template_kwargs": map[string]any{"enable_thinking": true}, "reasoning_effort": "low"},
	}}
	body := sentBody(t, Provider{Model: "glm-5.3", ReasoningEffort: "none", Contract: vllm})
	kwargs, _ := body["chat_template_kwargs"].(map[string]any)
	if kwargs["enable_thinking"] != false {
		t.Fatalf("none did not switch thinking off: %v", body)
	}
	if _, sent := body["reasoning_effort"]; sent {
		t.Fatalf("none sent an effort the contract does not name: %v", body)
	}
}

func TestAnEffortTheContractLacksIsFittedToTheClosestItHas(t *testing.T) {
	mistral := &Contract{Efforts: map[string]map[string]any{
		"low":  {"reasoning_effort": "low"},
		"high": {"reasoning_effort": "high"},
		"max":  {"reasoning_effort": "max"},
	}}
	body := sentBody(t, Provider{Model: "zai-glm-5-3", ReasoningEffort: "medium", Contract: mistral})
	if body["reasoning_effort"] != "low" {
		t.Fatalf("medium went out as %v, want low", body["reasoning_effort"])
	}
}

func TestAContractCapsTheTemperature(t *testing.T) {
	most, asked := 1.5, 2.0
	body := sentBody(t, Provider{Model: "zai-glm-5-3", Temperature: &asked, Contract: &Contract{MaxTemperature: &most}})
	if body["temperature"] != 1.5 {
		t.Fatalf("temperature %v, want 1.5", body["temperature"])
	}
}

func TestAModelThatDoesNotReasonGetsNoEffort(t *testing.T) {
	body := sentBody(t, Provider{Model: "mistral-medium-latest", ReasoningEffort: "high", Contract: &Contract{Efforts: map[string]map[string]any{}}})
	if _, sent := body["reasoning_effort"]; sent {
		t.Fatalf("an effort reached a model that does not reason: %v", body)
	}
}

func TestATemperatureTheModelRefusesIsSentAgainAtItsCapAndTheHostIsTold(t *testing.T) {
	var temps []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		temps = append(temps, body["temperature"])
		if len(temps) == 1 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":{"detail":[{"type":"less_than_equal","loc":["body","temperature"],"msg":"Input should be less than or equal to 1.5","input":2}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	asked := 2.0
	var told []string
	c, err := NewClient(Provider{BaseURL: srv.URL, Model: "zai-glm-5-3-flash", Temperature: &asked,
		OnFit: func(param, from, to string) { told = append(told, param, from, to) }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), CompletionRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err != nil {
		t.Fatalf("a refused temperature ended the call: %v", err)
	}
	if len(temps) != 2 || temps[1] != 1.5 {
		t.Fatalf("temperatures sent %v, want 2 then 1.5", temps)
	}
	if len(told) != 3 || told[0] != "temperature" || told[1] != "2" || told[2] != "1.5" {
		t.Fatalf("host told %v", told)
	}
}

func TestAContractWithoutEffortsLeavesTheEffortToTheNameGuess(t *testing.T) {
	most := 1.5
	body := sentBody(t, Provider{Model: "zai-glm-5-3", ReasoningEffort: "high", Contract: &Contract{MaxTemperature: &most}})
	if body["reasoning_effort"] != "high" {
		t.Fatalf("effort %v, want high from the guess", body["reasoning_effort"])
	}
}

func TestFitRewritesARelayedBodyAsTheProviderTakesIt(t *testing.T) {
	most := 1.5
	k := Contract{
		Efforts: map[string]map[string]any{
			"low":  {"reasoning_effort": "low"},
			"high": {"reasoning_effort": "high"},
		},
		MaxTemperature: &most,
	}
	body := map[string]any{"reasoning_effort": "none", "temperature": 2.0, "chat_template_kwargs": map[string]any{"x": 1}}
	k.Fit(body)
	if body["reasoning_effort"] != "low" || body["temperature"] != 1.5 {
		t.Fatalf("not fitted: %v", body)
	}
}

func TestFitDropsTheEffortOfAModelThatDoesNotReason(t *testing.T) {
	body := map[string]any{"reasoning_effort": "high"}
	Contract{Efforts: map[string]map[string]any{}}.Fit(body)
	if _, sent := body["reasoning_effort"]; sent {
		t.Fatalf("effort sent to a model that does not reason: %v", body)
	}
}

func TestFitWithoutEffortsSendsTheEffortAsAsked(t *testing.T) {
	body := map[string]any{"reasoning_effort": "medium"}
	Contract{}.Fit(body)
	if body["reasoning_effort"] != "medium" {
		t.Fatalf("effort changed without efforts: %v", body)
	}
}

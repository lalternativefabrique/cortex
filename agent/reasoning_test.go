package agent

import (
	"encoding/json"
	"testing"
)

func TestEffortIsCheckedBeforeItIsSent(t *testing.T) {
	c := &httpClient{}
	if c.SetReasoningEffort("medium") != true || c.ReasoningEffort() != "medium" {
		t.Fatal("a valid effort was refused")
	}
	if c.SetReasoningEffort("very hard") {
		t.Fatal("an effort no server accepts was let through")
	}
	if c.ReasoningEffort() != "medium" {
		t.Fatal("a refused value overwrote the one in force")
	}
}

func TestWithoutAContractTheEffortIsSentAsAskedWhateverTheModel(t *testing.T) {
	for _, model := range []string{"glm-5.3", "qwen3.5-397b-a17b", "deepseek-v4-flash", "mistral-medium-latest"} {
		c := &httpClient{provider: Provider{Model: model, ReasoningEffort: ReasoningEffortNone}}
		req, err := c.buildPayload(CompletionRequest{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(req)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if body["reasoning_effort"] != "none" || body["chat_template_kwargs"] != nil {
			t.Errorf("%s: body = %s, want reasoning_effort none and nothing guessed from the name", model, raw)
		}
	}
}

func TestNoEffortLeavesTheServerDefault(t *testing.T) {
	c := &httpClient{provider: Provider{Model: "qwen3.5-397b-a17b"}}
	req, _ := c.buildPayload(CompletionRequest{})
	raw, _ := json.Marshal(req)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if _, sent := body["reasoning_effort"]; sent {
		t.Fatalf("body = %s, an effort nobody asked for was sent", raw)
	}
}

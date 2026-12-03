package agent

import (
	"encoding/json"
	"maps"
	"slices"
)

// Contract is how one provider takes one model's parameters. The host keeps
// it and hands it over; cortex knows no model.
type Contract struct {
	// Efforts maps each reasoning effort the model takes to the JSON merged
	// into the request body. An effort it lacks is fitted to the closest it
	// has; an empty map is a model that does not reason; nil sends the
	// effort as asked, in reasoning_effort.
	Efforts map[string]map[string]any `json:"efforts" yaml:"efforts"`
	// MaxTemperature caps the temperature sent, when the provider does.
	MaxTemperature *float64 `json:"maxTemperature,omitempty" yaml:"maxTemperature,omitempty"`
}

func (k Contract) capTemperature(req *wireRequest) {
	if t := req.Temperature; t != nil && k.MaxTemperature != nil && *t > *k.MaxTemperature {
		most := *k.MaxTemperature
		req.Temperature = &most
	}
}

func (k Contract) applyEffort(effort string, req *wireRequest) {
	if effort == "" {
		return
	}
	if taken := closestEffort(effort, slices.Collect(maps.Keys(k.Efforts))); taken != "" {
		req.Extra = k.Efforts[taken]
	}
}

// MarshalJSON sends the request with Extra merged in, nested objects merged
// key by key.
func (r wireRequest) MarshalJSON() ([]byte, error) {
	type plain wireRequest
	body, err := json.Marshal(plain(r))
	if err != nil || len(r.Extra) == 0 {
		return body, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	merge(out, r.Extra)
	return json.Marshal(out)
}

func merge(into, from map[string]any) {
	for k, v := range from {
		sub, isMap := v.(map[string]any)
		have, hasMap := into[k].(map[string]any)
		if isMap && hasMap {
			merge(have, sub)
			continue
		}
		into[k] = v
	}
}

// Fit applies the contract to a request body another loop built, as a relay
// forwards it: the temperature capped, the asked reasoning_effort replaced by
// what the provider takes for the closest effort the model has.
func (k Contract) Fit(body map[string]any) {
	if t, ok := body["temperature"].(float64); ok && k.MaxTemperature != nil && t > *k.MaxTemperature {
		body["temperature"] = *k.MaxTemperature
	}
	effort, ok := body["reasoning_effort"].(string)
	if !ok || k.Efforts == nil {
		return
	}
	delete(body, "reasoning_effort")
	if taken := closestEffort(effort, slices.Collect(maps.Keys(k.Efforts))); taken != "" {
		merge(body, maps.Clone(k.Efforts[taken]))
	}
}

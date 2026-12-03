package agent

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

var (
	supportedEfforts = regexp.MustCompile(`(?i)supported values?:?\s*\[([^\]]*)\]`)
	quotedWord       = regexp.MustCompile(`['"]([a-zA-Z]+)['"]`)
)

// effortScale orders the efforts servers name, from most thinking to none:
// some accept "max" or "minimal", some refuse "medium" or "none".
var effortScale = []string{"max", "high", "medium", "low", "minimal", ReasoningEffortNone}

// fittedEffort reads a 400 that refuses the asked reasoning_effort and lists
// the values the model takes, and returns the closest one that thinks no
// more than asked, else the least of those above it.
func fittedEffort(err error, asked string) (string, bool) {
	var api *APIError
	if asked == "" || !errors.As(err, &api) || api.StatusCode != http.StatusBadRequest || !strings.Contains(api.Body, "reasoning_effort") {
		return "", false
	}
	list := supportedEfforts.FindStringSubmatch(api.Body)
	if list == nil {
		return "", false
	}
	var offered []int
	for _, m := range quotedWord.FindAllStringSubmatch(list[1], -1) {
		if i := slices.Index(effortScale, strings.ToLower(m[1])); i >= 0 {
			offered = append(offered, i)
		}
	}
	at := slices.Index(effortScale, asked)
	if len(offered) == 0 || at < 0 {
		return "", false
	}
	slices.Sort(offered)
	for _, i := range offered {
		if i >= at {
			return effortScale[i], effortScale[i] != asked
		}
	}
	fit := effortScale[offered[len(offered)-1]]
	return fit, fit != asked
}

// withFittedEffort runs call once more when the server refused the effort
// asked and named those it takes, and keeps the fitted one for later calls.
func (c *httpClient) withFittedEffort(call func() error) error {
	err := call()
	fit, ok := fittedEffort(err, c.provider.ReasoningEffort)
	if !ok {
		return err
	}
	slog.Warn("agent: reasoning effort not taken by the model, using the closest it takes",
		"model", c.provider.Model, "asked", c.provider.ReasoningEffort, "used", fit)
	c.provider.ReasoningEffort = fit
	return call()
}

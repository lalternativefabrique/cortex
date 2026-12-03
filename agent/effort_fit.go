package agent

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	supportedEfforts = regexp.MustCompile(`(?i)supported values?:?\s*\[([^\]]*)\]`)
	quotedWord       = regexp.MustCompile(`['"]([a-zA-Z]+)['"]`)
	temperatureCap   = regexp.MustCompile(`(?i)less than or equal to ([0-9]+(?:\.[0-9]+)?)`)
)

// effortScale orders the efforts servers name, from most thinking to none:
// some accept "max" or "minimal", some refuse "medium" or "none".
var effortScale = []string{"max", "high", "medium", "low", "minimal", ReasoningEffortNone}

// closestEffort returns, of the efforts offered, the asked one, else the
// closest that thinks no more than asked, else the least of those above it.
func closestEffort(asked string, offered []string) string {
	if slices.Contains(offered, asked) {
		return asked
	}
	at := slices.Index(effortScale, asked)
	var ranks []int
	for _, o := range offered {
		if i := slices.Index(effortScale, o); i >= 0 {
			ranks = append(ranks, i)
		}
	}
	if at < 0 || len(ranks) == 0 {
		return ""
	}
	slices.Sort(ranks)
	for _, i := range ranks {
		if i >= at {
			return effortScale[i]
		}
	}
	return effortScale[ranks[len(ranks)-1]]
}

func refused(err error) (*APIError, bool) {
	var api *APIError
	if !errors.As(err, &api) {
		return nil, false
	}
	return api, api.StatusCode == http.StatusBadRequest || api.StatusCode == http.StatusUnprocessableEntity
}

// fittedEffort reads a refusal of the asked reasoning_effort that lists the
// values the model takes, and returns the closest of them.
func fittedEffort(err error, asked string) (string, bool) {
	api, ok := refused(err)
	if asked == "" || !ok || !strings.Contains(api.Body, "reasoning_effort") {
		return "", false
	}
	list := supportedEfforts.FindStringSubmatch(api.Body)
	if list == nil {
		return "", false
	}
	var offered []string
	for _, m := range quotedWord.FindAllStringSubmatch(list[1], -1) {
		offered = append(offered, strings.ToLower(m[1]))
	}
	fit := closestEffort(asked, offered)
	return fit, fit != "" && fit != asked
}

// fittedTemperature reads a refusal of the asked temperature that names the
// highest the model takes.
func fittedTemperature(err error, asked *float64) (float64, bool) {
	api, ok := refused(err)
	if asked == nil || !ok || !strings.Contains(api.Body, "temperature") {
		return 0, false
	}
	m := temperatureCap.FindStringSubmatch(api.Body)
	if m == nil {
		return 0, false
	}
	most, perr := strconv.ParseFloat(m[1], 64)
	if perr != nil || *asked <= most {
		return 0, false
	}
	return most, true
}

// withFitted runs call once more when the server refused a parameter and
// named the values it takes, keeps the fitted one for later calls and tells
// the host through OnFit.
func (c *httpClient) withFitted(call func() error) error {
	err := call()
	if fit, ok := fittedEffort(err, c.provider.ReasoningEffort); ok {
		c.fitted("reasoning_effort", c.provider.ReasoningEffort, fit)
		c.provider.ReasoningEffort = fit
		return call()
	}
	if fit, ok := fittedTemperature(err, c.provider.Temperature); ok {
		c.fitted("temperature", strconv.FormatFloat(*c.provider.Temperature, 'f', -1, 64), strconv.FormatFloat(fit, 'f', -1, 64))
		c.provider.Temperature = &fit
		return call()
	}
	return err
}

func (c *httpClient) fitted(param, asked, used string) {
	slog.Warn("agent: parameter not taken by the model, using the closest it takes",
		"model", c.provider.Model, "param", param, "asked", asked, "used", used)
	if c.provider.OnFit != nil {
		c.provider.OnFit(param, asked, used)
	}
}

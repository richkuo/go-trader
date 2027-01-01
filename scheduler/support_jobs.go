package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	supportJobEnginePython = "python"
	supportJobEngineGo     = "go"

	supportJobsDefaultDIMomentum = supportJobEnginePython
	supportJobsDefaultModelCalls = supportJobEnginePython

	supportJobSourceConfig  = "config"
	supportJobSourceDefault = "default"
)

type SupportJobsConfig struct {
	DIMomentum string `json:"di_momentum,omitempty"`
	ModelCalls string `json:"model_calls,omitempty"`
}

var supportJobsFields = []struct {
	Name   string
	Values []string
}{
	{Name: "di_momentum", Values: []string{supportJobEngineGo, supportJobEnginePython}},
	{Name: "model_calls", Values: []string{supportJobEngineGo, supportJobEnginePython}},
}

type supportJobView struct {
	Engine     string `json:"engine"`
	Source     string `json:"source"`
	Generation int64  `json:"generation"`
}

func (v supportJobView) String() string {
	return v.Engine + " (" + v.Source + ")"
}

type supportJobsStatusView struct {
	DIMomentum supportJobView `json:"di_momentum"`
	ModelCalls modelCallsView `json:"model_calls"`
}

func (cfg *Config) diMomentumEngine() supportJobView {
	if cfg == nil || cfg.SupportJobs == nil || cfg.SupportJobs.DIMomentum == "" {
		return supportJobView{Engine: supportJobsDefaultDIMomentum, Source: supportJobSourceDefault}
	}
	return supportJobView{Engine: cfg.SupportJobs.DIMomentum, Source: supportJobSourceConfig}
}

func (cfg *Config) modelCallsEngine() supportJobView {
	if cfg == nil || cfg.SupportJobs == nil || cfg.SupportJobs.ModelCalls == "" {
		return supportJobView{Engine: supportJobsDefaultModelCalls, Source: supportJobSourceDefault}
	}
	return supportJobView{Engine: cfg.SupportJobs.ModelCalls, Source: supportJobSourceConfig}
}

type jsonObjectField struct {
	Name  string
	Value json.RawMessage
}

func jsonObjectFields(data []byte) ([]jsonObjectField, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	open, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if open != json.Delim('{') {
		return nil, fmt.Errorf("not an object")
	}
	var fields []jsonObjectField
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return nil, err
		}
		f := jsonObjectField{Name: name.(string)}
		if err := dec.Decode(&f.Value); err != nil {
			return nil, err
		}
		fields = append(fields, f)
	}
	return fields, nil
}

func validateSupportJobsJSON(data []byte) []string {
	root, err := jsonObjectFields(data)
	if err != nil {
		return nil
	}
	var errs []string
	blocks := 0
	for _, entry := range root {
		if !strings.EqualFold(entry.Name, "support_jobs") {
			continue
		}
		if entry.Name != "support_jobs" {
			errs = append(errs, fmt.Sprintf("unknown root key %q (did you mean support_jobs?)", entry.Name))
			continue
		}
		if blocks++; blocks == 2 {
			errs = append(errs, "support_jobs appears more than once")
		}
		errs = append(errs, validateSupportJobsBlock(entry.Value)...)
	}
	return errs
}

func validateSupportJobsBlock(raw json.RawMessage) []string {
	if string(raw) == "null" {
		return nil
	}
	names := make([]string, len(supportJobsFields))
	for i, f := range supportJobsFields {
		names[i] = f.Name
	}
	allowed := strings.Join(names, ", ")
	block, err := jsonObjectFields(raw)
	if err != nil {
		return []string{"support_jobs must be an object with the fields " + allowed}
	}
	var errs []string
	seen := map[string]int{}
	for _, entry := range block {
		i := slices.Index(names, entry.Name)
		if i < 0 {
			errs = append(errs, fmt.Sprintf("support_jobs: unknown field %q (allowed fields: %s)", entry.Name, allowed))
			continue
		}
		if seen[entry.Name]++; seen[entry.Name] == 2 {
			errs = append(errs, fmt.Sprintf("support_jobs.%s appears more than once", entry.Name))
		}
		var value string
		if err := json.Unmarshal(entry.Value, &value); err != nil || !slices.Contains(supportJobsFields[i].Values, value) {
			errs = append(errs, fmt.Sprintf("support_jobs.%s must be \"%s\", got %s", entry.Name, strings.Join(supportJobsFields[i].Values, `" or "`), string(entry.Value)))
		}
	}
	return errs
}

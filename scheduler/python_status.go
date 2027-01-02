package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

type pythonStatusView struct {
	Generation  int64                         `json:"generation"`
	Interpreter string                        `json:"interpreter"`
	Required    []pythonRequirementView       `json:"required"`
	Tools       map[string]pythonToolViewJSON `json:"tools"`
}

type pythonRequirementView struct {
	Script    string `json:"script"`
	Operation string `json:"operation"`
	Reasons   string `json:"reasons"`
	Result    string `json:"result"`
}

type pythonToolViewJSON struct {
	Script    string     `json:"script"`
	State     string     `json:"state"`
	Reason    string     `json:"reason,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

func (c pythonContract) requirement(result string) pythonRequirementView {
	if c.Unverified {
		result = "unverified"
	}
	return pythonRequirementView{Script: c.Key.Script, Operation: c.Key.Operation, Reasons: cleanPythonDetail(c.reasonText()), Result: result}
}

func (g *pythonContractGuard) status() *pythonStatusView {
	gen := g.active.Load()
	if gen == nil {
		return nil
	}
	view := &pythonStatusView{Generation: gen.Number, Interpreter: gen.Interpreter.String(), Required: []pythonRequirementView{}, Tools: map[string]pythonToolViewJSON{}}
	view.Required = append(view.Required, gen.Required...)
	for _, c := range gen.Set.list(pythonContractOptional) {
		st := gen.tool(c.Key.Operation)
		view.Tools[c.Key.Operation] = pythonToolViewJSON{Script: c.Key.Script, State: st.State.String(), Reason: st.Reason, CheckedAt: timePtr(st.CheckedAt)}
	}
	return view
}

const pythonInspectRuntimeState = "unknown (ask the daemon at /status)"

type pythonInspectView struct {
	Interpreter  string                  `json:"interpreter"`
	Required     []pythonRequirementView `json:"required"`
	Tools        []pythonInspectTool     `json:"optional_tools"`
	RuntimeState string                  `json:"runtime_state"`
}

type pythonInspectTool struct {
	Tool   string `json:"tool"`
	Script string `json:"script"`
}

func inspectPythonContracts(cfg *Config) pythonContractSet {
	holdPythonStatusToken(cfg)
	return pythonContractsForConfig(cfg)
}

func inspectPython(set pythonContractSet, strategies ...string) pythonInspectView {
	view := pythonInspectView{Interpreter: currentPythonInterpreter().String(), Required: []pythonRequirementView{}, Tools: []pythonInspectTool{}, RuntimeState: pythonInspectRuntimeState}
	for _, c := range set.list() {
		c.Reasons = slices.DeleteFunc(slices.Clone(c.Reasons), func(r pythonContractReason) bool {
			return r.Strategy != "" && !slices.Contains(strategies, r.Strategy)
		})
		switch {
		case len(c.Reasons) == 0:
		case c.Use == pythonContractOptional:
			view.Tools = append(view.Tools, pythonInspectTool{Tool: c.Key.Operation, Script: c.Key.Script})
		default:
			view.Required = append(view.Required, c.requirement("unchecked"))
		}
	}
	return view
}

func (v pythonInspectView) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Python requirements (from this config and this environment)\n  interpreter:         %s %s\n", pythonInterpreterPath, v.Interpreter)
	if len(v.Required) == 0 {
		b.WriteString("  required:            none\n")
	}
	for _, r := range v.Required {
		fmt.Fprintf(&b, "  required:            %s %s (%s)\n", r.Script, r.Operation, r.Reasons)
	}
	for _, t := range v.Tools {
		fmt.Fprintf(&b, "  optional tool:       %s (%s)\n", t.Tool, t.Script)
	}
	fmt.Fprintf(&b, "  Runtime state: %s\n", v.RuntimeState)
	return b.String()
}

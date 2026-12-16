package parser

import (
	"encoding/json"
	"strings"
)

// knownBackgroundEndsPatterns holds the endsPattern of VS Code's built-in
// background problem matchers, so a task using one by name (e.g.
// "problemMatcher": "$tsc-watch") still gates its dependents correctly.
var knownBackgroundEndsPatterns = map[string]string{
	"$tsc-watch": `^\s*(?:message TS6042:|\[?\D*.{1,2}[:.].{1,2}[:.].{1,2}\]? -) (?:Compilation complete\.|Found \d+ errors?\.) Watching for file changes\.`,
}

// endsPatternFrom extracts the background endsPattern from a task's
// problemMatcher, which may be a name ("$tsc-watch"), an object, or an array
// of either. It returns "" when no matcher defines one; such a background
// task is treated as ready as soon as it starts.
func endsPatternFrom(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	var name string
	if err := json.Unmarshal(raw, &name); err == nil {
		return knownBackgroundEndsPatterns[strings.TrimSpace(name)]
	}

	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, item := range list {
			if p := endsPatternFrom(item); p != "" {
				return p
			}
		}
		return ""
	}

	var obj struct {
		Base       string `json:"base"`
		Background *struct {
			EndsPattern json.RawMessage `json:"endsPattern"`
		} `json:"background"`
		// Older name for "background".
		Watching *struct {
			EndsPattern json.RawMessage `json:"endsPattern"`
		} `json:"watching"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	bg := obj.Background
	if bg == nil {
		bg = obj.Watching
	}
	if bg != nil {
		if p := patternString(bg.EndsPattern); p != "" {
			return p
		}
	}
	if obj.Base != "" {
		return knownBackgroundEndsPatterns[obj.Base]
	}
	return ""
}

// patternString reads a pattern given as a string or as {"regexp": string}.
func patternString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		Regexp string `json:"regexp"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.Regexp
	}
	return ""
}

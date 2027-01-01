package optionengine

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

//go:embed setup_strategies.json
var setupStrategiesJSON []byte

type SetupStrategy struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

func SetupStrategies() ([]SetupStrategy, error) {
	var out []SetupStrategy
	if err := json.Unmarshal(setupStrategiesJSON, &out); err != nil {
		return nil, fmt.Errorf("options strategy list: invalid JSON: %w", err)
	}
	if len(out) == 0 {
		return nil, errors.New("options strategy list: no entries")
	}
	seen := make(map[string]bool, len(out))
	for i, s := range out {
		switch {
		case strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.ID) != s.ID:
			return nil, fmt.Errorf("options strategy list: entry %d has a malformed id %q", i, s.ID)
		case strings.TrimSpace(s.Description) == "":
			return nil, fmt.Errorf("options strategy list: entry %q has no description", s.ID)
		case seen[s.ID]:
			return nil, fmt.Errorf("options strategy list: duplicate entry %q", s.ID)
		}
		seen[s.ID] = true
	}
	return out, nil
}

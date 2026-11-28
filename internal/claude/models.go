package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Model is one model Claude Code offers an account.
type Model struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Description string `json:"description,omitempty"`
	// Efforts lists the --effort levels the model takes, lowest first.
	Efforts          []string `json:"efforts"`
	AdaptiveThinking bool     `json:"adaptive_thinking"`
}

// reportedModel is one entry of the initialize response.
type reportedModel struct {
	Value                    string   `json:"value"`
	ResolvedModel            string   `json:"resolvedModel"`
	DisplayName              string   `json:"displayName"`
	Description              string   `json:"description"`
	SupportsEffort           bool     `json:"supportsEffort"`
	SupportedEffortLevels    []string `json:"supportedEffortLevels"`
	SupportsAdaptiveThinking bool     `json:"supportsAdaptiveThinking"`
}

const modelsRequestID = "models"

// ListModels asks Claude Code which models the account may use. The list is
// the answer to the initialize control request: no model is called. The
// options need Binary, ConfigDir and WorkDir.
func ListModels(ctx context.Context, options Options) ([]Model, error) {
	options.NonessentialTraffic = true
	process, err := Start(ctx, options)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Later events must not block the reader while the process exits.
		go func() {
			for range process.Events() {
			}
		}()
		process.Close()
	}()
	if err := process.Control(modelsRequestID, map[string]any{"subtype": "initialize"}); err != nil {
		return nil, err
	}
	for {
		select {
		case <-ctx.Done():
			process.Kill()
			return nil, ctx.Err()
		case event, open := <-process.Events():
			if !open {
				return nil, fmt.Errorf("claude ended before the model list: %s", process.Failure())
			}
			if event.Type != "control_response" {
				continue
			}
			var response ControlResponse
			if err := json.Unmarshal(event.Response, &response); err != nil {
				return nil, fmt.Errorf("control response: %w", err)
			}
			if response.RequestID != modelsRequestID {
				continue
			}
			if response.Subtype != "success" {
				return nil, fmt.Errorf("initialize: %s", response.Error)
			}
			var initialized struct {
				Models []reportedModel `json:"models"`
			}
			if err := json.Unmarshal(response.Response, &initialized); err != nil {
				return nil, fmt.Errorf("initialize response: %w", err)
			}
			models := accountModels(initialized.Models)
			if len(models) == 0 {
				return nil, errors.New("claude reported no models")
			}
			return models, nil
		}
	}
}

// accountModels turns the picker entries into one model per id. Aliases
// such as "opus" resolve to full ids. The "default" entry repeats another
// model under a generic name, so it counts only when nothing else lists
// that model.
func accountModels(reported []reportedModel) []Model {
	ordered := make([]reportedModel, 0, len(reported))
	var defaults []reportedModel
	for _, entry := range reported {
		if entry.Value == "default" {
			defaults = append(defaults, entry)
			continue
		}
		ordered = append(ordered, entry)
	}
	ordered = append(ordered, defaults...)
	models := []Model{}
	seen := map[string]bool{}
	for _, entry := range ordered {
		id := entry.ResolvedModel
		if id == "" {
			id = entry.Value
		}
		if !strings.HasPrefix(id, "claude-") || seen[id] {
			continue
		}
		seen[id] = true
		efforts := []string{}
		if entry.SupportsEffort {
			efforts = append(efforts, entry.SupportedEffortLevels...)
		}
		models = append(models, Model{
			ID:               id,
			DisplayName:      entry.DisplayName,
			Description:      entry.Description,
			Efforts:          efforts,
			AdaptiveThinking: entry.SupportsAdaptiveThinking,
		})
	}
	return models
}

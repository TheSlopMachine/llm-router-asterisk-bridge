package server

import (
	"slices"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

// Card is a model in the shape the llm-router get_model_infos handler
// returns, so the plugin passes it through.
type Card struct {
	Name             string     `json:"name"`
	DisplayName      string     `json:"display_name"`
	Description      string     `json:"description,omitempty"`
	ContextWindow    int        `json:"context_window,omitempty"`
	MaxTokens        int        `json:"max_tokens,omitempty"`
	InputModalities  []string   `json:"input_modalities"`
	OutputModalities []string   `json:"output_modalities"`
	Endpoints        []string   `json:"endpoints"`
	Capabilities     []string   `json:"capabilities"`
	Reasoning        *Reasoning `json:"reasoning,omitempty"`
}

// Reasoning lists the effort levels of a model, highest first.
type Reasoning struct {
	SupportedEfforts []string `json:"supported_efforts"`
	DefaultEnabled   bool     `json:"default_enabled"`
}

// Cards turns harness models into cards. A model without effort levels has
// no reasoning.
func Cards(models []harness.Model) []Card {
	cards := make([]Card, 0, len(models))
	for _, model := range models {
		input := model.Input
		if len(input) == 0 {
			input = []string{"text"}
		}
		card := Card{
			Name:             model.ID,
			DisplayName:      model.DisplayName,
			Description:      model.Description,
			ContextWindow:    model.ContextWindow,
			MaxTokens:        model.MaxOutput,
			InputModalities:  input,
			OutputModalities: []string{"text"},
			Endpoints:        []string{"chat/completions"},
			Capabilities:     []string{"tools"},
		}
		if card.DisplayName == "" {
			card.DisplayName = model.ID
		}
		if len(model.Efforts) > 0 {
			highestFirst := slices.Clone(model.Efforts)
			slices.Reverse(highestFirst)
			card.Capabilities = []string{"tools", "reasoning", "structured_outputs"}
			card.Reasoning = &Reasoning{SupportedEfforts: highestFirst, DefaultEnabled: true}
		}
		cards = append(cards, card)
	}
	return cards
}

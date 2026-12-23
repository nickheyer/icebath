package acp

import (
	"context"
	"slices"
	"strconv"

	"github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// told converts an Option into its ACP SessionConfigOption representation.
func told(option Option) acp.SessionConfigOption {
	out := acp.SessionConfigOption{ID: option.ID, Name: option.Title, Category: option.Kind, Value: option.Value}
	for _, choice := range option.Choices {
		out.Choices = append(out.Choices, acp.ConfigChoice{Value: choice.Value, Name: choice.Title, Description: choice.About})
	}
	return out
}

// tellable converts the options an editor can set to ACP SessionConfigOptions, leaving out the ones that are off.
func tellable(options []Option) []acp.SessionConfigOption {
	out := make([]acp.SessionConfigOption, 0, len(options))
	for _, option := range options {
		if option.Off == "" {
			out = append(out, told(option))
		}
	}
	return out
}

// of returns the first option matching kind.
func of(options []Option, kind string) (Option, bool) {
	at := slices.IndexFunc(options, func(option Option) bool { return option.Kind == kind && option.Off == "" })
	if at < 0 {
		return Option{}, false
	}
	return options[at], true
}

// state builds the ACP SessionState from options, populating legacy Modes and Models fields alongside ConfigOptions.
func state(options []Option) *acp.SessionState {
	out := &acp.SessionState{ConfigOptions: tellable(options)}
	if mode, ok := of(options, Mode); ok {
		out.Modes = &acp.SessionModeState{CurrentModeID: mode.Value, AvailableModes: []acp.SessionMode{}}
		for _, choice := range mode.Choices {
			out.Modes.AvailableModes = append(out.Modes.AvailableModes, acp.SessionMode{ID: choice.Value, Name: choice.Title, Description: choice.About})
		}
	}
	if model, ok := of(options, Model); ok {
		out.Models = &acp.SessionModelState{CurrentModelID: model.Value, AvailableModels: []acp.ModelInfo{}}
		for _, choice := range model.Choices {
			out.Models.AvailableModels = append(out.Models.AvailableModels, acp.ModelInfo{ModelID: choice.Value, Name: choice.Title, Description: choice.About})
		}
	}
	return out
}

// take validates and applies an option value, returning an optional confirmation notice.
func take(ctx context.Context, option Option, value string) (string, error) {
	if option.Off != "" {
		return "", acp.InvalidParams(option.Off)
	}
	if !slices.ContainsFunc(option.Choices, func(choice Choice) bool { return choice.Value == value }) {
		return "", acp.InvalidParams(option.Title + " cannot be set to " + strconv.Quote(value) + ".")
	}
	note, err := option.Set(ctx, value)
	if err != nil {
		return "", acp.InvalidParams(strs.Full(err.Error()))
	}
	return note, nil
}

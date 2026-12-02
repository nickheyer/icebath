package acp

import (
	"context"
	"slices"
	"strconv"

	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// An option as an editor is told it
func told(option Option) acp.SessionConfigOption {
	out := acp.SessionConfigOption{ID: option.ID, Name: option.Title, Category: option.Kind, Value: option.Value}
	for _, choice := range option.Choices {
		out.Choices = append(out.Choices, acp.ConfigChoice{Value: choice.Value, Name: choice.Title, Description: choice.About})
	}
	return out
}

// The options as an editor is told them
func tellable(options []Option) []acp.SessionConfigOption {
	out := make([]acp.SessionConfigOption, len(options))
	for i, option := range options {
		out[i] = told(option)
	}
	return out
}

// The first option of the kind, false when the session has none
func of(options []Option, kind string) (Option, bool) {
	at := slices.IndexFunc(options, func(option Option) bool { return option.Kind == kind })
	if at < 0 {
		return Option{}, false
	}
	return options[at], true
}

// What an editor is told it can set on a session: every option, with the one that says how the session works as its modes too and the
// one that picks its model as its models, which editors that know no options read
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

// Has the session take a value for the option, refused for one that is none of its choices; what the person is told of it beside, empty
// for nothing
func take(ctx context.Context, option Option, value string) (string, error) {
	if !slices.ContainsFunc(option.Choices, func(choice Choice) bool { return choice.Value == value }) {
		return "", acp.InvalidParams(option.Title + " can't be set to " + strconv.Quote(value) + ".")
	}
	note, err := option.Set(ctx, value)
	if err != nil {
		return "", acp.InvalidParams(strs.Full(err.Error()))
	}
	return note, nil
}

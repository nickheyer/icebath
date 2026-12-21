package server

import (
	"context"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// Pickers lists the styles a profile can use and the backdrop pictures, for the settings that pick one.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{
		{Kind: appconfig.PickStyle, Search: true, Choices: s.pickStyles},
		{Kind: appconfig.PickPicture, Custom: true, Local: true, Choices: pickPictures},
	}
}

// pickPictures lists the backdrop that comes with icebath. Any other backdrop is an image file on the computer of the client that
// draws it, which the person types as a path.
func pickPictures(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
	return config.PickerResult{Options: []config.PickerOption{
		{Value: appconfig.PictureOwn, Title: strs.Capital(appconfig.PictureOwn), About: "The art that comes with icebath"},
	}}, nil
}

// pickStyles lists the built-in styles, then the profile's own, then the ones extensions bundle.
func (s *service) pickStyles(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	styles, _ := s.verbs.Styles(ctx, cfg)
	for _, style := range styles {
		option := config.PickerOption{Value: style.GetName(), Title: strs.Capital(style.GetName()), About: style.GetAbout()}
		switch style.GetSource() {
		case appv1.StyleSource_STYLE_SOURCE_PROFILE:
			option.Group = "Yours"
		case appv1.StyleSource_STYLE_SOURCE_EXTENSION:
			option.Group = style.GetExtension()
		default:
			option.Group = "Built in"
			if style.GetName() == stylefile.DefaultName {
				option.Badge = "Default"
			}
		}
		result.Options = append(result.Options, option)
	}
	return result, nil
}

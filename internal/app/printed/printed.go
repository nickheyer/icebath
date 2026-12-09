// Package printed draws markdown for commands in the app's style. A command that prints a reply on a terminal draws it here when the
// terminal app is the frontend, in the style that the profile's app settings pick.
package printed

import (
	"context"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Where a drawing finds styles beyond the built-in styles, in the order the app looks: the profile's styles first, so a profile style wins
// over an extension style with the same name
const (
	profileSource    = "profile"
	extensionsSource = "extensions"
)

// Markdown draws markdown in the style that a profile's app settings pick. Its renderer caches the drawing for each style and width.
type Markdown struct {
	drawn *render.Markdown
}

// New returns a drawing of markdown in the app's style, for the command line host to give its commands
func New() *Markdown {
	return &Markdown{drawn: render.NewMarkdown()}
}

// Styled reads the style the profile uses and returns a drawing in it, at the width given for each markdown text
func (m *Markdown) Styled(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string {
	style := styleOf(ctx, conn, profile)
	return func(markdown string, width int) string {
		return m.drawn.Render(markdown, width, style)
	}
}

// styleOf returns the style to draw in. Style in the profile's app settings picks it, and Light style picks it in its place when Color mode
// is light. The name is looked up among the built-in styles first, then the profile's styles, then the styles that its extensions bring.
// When no style has the name, the drawing uses the default style.
func styleOf(ctx context.Context, conn *connect.Client, profile string) theme.Theme {
	settings := configv1connect.NewConfigServiceClient(conn)
	name := wordsOf(ctx, settings, appconfig.Style, profile, stylefile.DefaultName)
	if wordsOf(ctx, settings, appconfig.Mode, profile, appconfig.ModeAuto) == appconfig.ModeLight {
		name = wordsOf(ctx, settings, appconfig.Light, profile, appconfig.LightDefault)
	}
	styles := theme.NewSet()
	styles.Replace(profileSource, profileStyles(ctx, conn, profile))
	styles.Replace(extensionsSource, extensionStyles(ctx, conn, profile))
	if style, ok := styles.Named(name); ok {
		return style
	}
	style, _ := theme.Named(stylefile.DefaultName)
	return style
}

// wordsOf returns the words a setting comes to for use, and the fallback when the setting can't be read or comes to no words
func wordsOf(ctx context.Context, settings configv1connect.ConfigServiceClient, key, profile, fallback string) string {
	setting, err := settings.Value(ctx, &configv1.ValueRequest{Key: key, Profile: profile, Raw: true})
	if err != nil || !setting.GetFound() {
		return fallback
	}
	var value any
	if yaml.Unmarshal([]byte(setting.GetJson()), &value) != nil {
		return fallback
	}
	text, _ := value.(string)
	return strs.Filled(text, fallback)
}

// profileStyles returns the styles in the profile's styles folder. The app skips a style file that it can't read, and so does this list.
func profileStyles(ctx context.Context, conn *connect.Client, profile string) []theme.Theme {
	response, err := appv1connect.NewAppServiceClient(conn).Skins(ctx, &appv1.SkinsRequest{Profile: profile})
	if err != nil {
		return nil
	}
	var styles []theme.Theme
	for _, skin := range response.GetSkins() {
		if style, err := theme.Parse(skin.GetName(), skin.GetData()); err == nil {
			styles = append(styles, style)
		}
	}
	return styles
}

// extensionStyles returns the styles that the profile's extensions bring. A style file that can't be read is skipped here too.
func extensionStyles(ctx context.Context, conn *connect.Client, profile string) []theme.Theme {
	response, err := extensionsv1connect.NewExtensionServiceClient(conn).Skins(ctx, &extensionsv1.SkinsRequest{Profile: profile})
	if err != nil {
		return nil
	}
	var styles []theme.Theme
	for _, skin := range response.GetSkins() {
		if style, err := theme.Parse(skin.GetName(), []byte(skin.GetData())); err == nil {
			styles = append(styles, style)
		}
	}
	return styles
}

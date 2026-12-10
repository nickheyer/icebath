// Package printed renders CLI markdown output using the active profile's configured app style.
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

// Style lookup sources ordered by precedence (profile overrides extensions).
const (
	profileSource    = "profile"
	extensionsSource = "extensions"
)

// Markdown renders markdown styled by profile settings, caching renderers by style and width.
type Markdown struct {
	drawn *render.Markdown
}

// New creates a Markdown renderer.
func New() *Markdown {
	return &Markdown{drawn: render.NewMarkdown()}
}

// Styled resolves the profile's theme and returns a width-bounded markdown render function.
func (m *Markdown) Styled(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string {
	style := styleOf(ctx, conn, profile)
	return func(markdown string, width int) string {
		return m.drawn.Render(markdown, width, style)
	}
}

// styleOf resolves the active theme from app settings, checking built-in, profile, and extension styles.
func styleOf(ctx context.Context, conn *connect.Client, profile string) theme.Theme {
	settings := configv1connect.NewConfigServiceClient(conn)
	name := stringSetting(ctx, settings, appconfig.Style, profile, stylefile.DefaultName)
	if stringSetting(ctx, settings, appconfig.Mode, profile, appconfig.ModeAuto) == appconfig.ModeLight {
		name = stringSetting(ctx, settings, appconfig.Light, profile, appconfig.LightDefault)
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

// stringSetting reads a raw string config value or returns fallback.
func stringSetting(ctx context.Context, settings configv1connect.ConfigServiceClient, key, profile, fallback string) string {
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

// profileStyles loads valid styles from the profile's styles folder.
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

// extensionStyles loads valid styles provided by extensions.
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

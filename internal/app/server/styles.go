package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// forkSuffix is appended to the editable profile copy of a built-in or extension style.
const forkSuffix = "-custom"

// styleMode is the permission of a new style file.
const styleMode = 0o644

// hexColor matches the only color form Paint accepts.
var hexColor = lazyRegexp(`^#[0-9a-fA-F]{6}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Style entry paired with the raw YAML file data copied when forked.
type worn struct {
	style *appv1.Style
	// data holds the style file for profile and extension styles.
	data []byte
}

// Verbs is the style verb layer that AppService and the /style command share, so both read one catalog and edit a style file under
// one lock.
type Verbs struct {
	// Extensions host whose enabled extensions bundle styles.
	extensions *extensions.Extensions
	// mu serializes style edits so two edits of one file never read the same contents.
	mu sync.Mutex
}

// Styles lists every style the profile can use and marks the active one.
func (s *service) Styles(ctx context.Context, request *appv1.StylesRequest) (*appv1.StylesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	styles, active := s.verbs.Styles(ctx, cfg)
	return &appv1.StylesResponse{Styles: styles, Active: active, Light: lightStyle(cfg), Parts: stylefile.Parts()}, nil
}

// Styles returns every style cfg's profile can use, with the active one marked, and the name of the active style.
func (v *Verbs) Styles(ctx context.Context, cfg *config.Config) ([]*appv1.Style, string) {
	active := activeStyle(cfg)
	var styles []*appv1.Style
	for _, each := range v.catalog(ctx, cfg) {
		each.style.Active = each.style.GetName() == active
		styles = append(styles, each.style)
	}
	return styles, active
}

// Wear makes the named style the profile's active style.
func (s *service) Wear(ctx context.Context, request *appv1.WearRequest) (*appv1.WearResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name, err := s.verbs.Wear(ctx, cfg, request.GetName())
	if err != nil {
		return nil, err
	}
	return &appv1.WearResponse{Name: name}, nil
}

// Wear makes the named style the active style of cfg's profile and returns its name as the catalog spells it.
func (v *Verbs) Wear(ctx context.Context, cfg *config.Config, name string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	catalog := v.catalog(ctx, cfg)
	found, ok := named(catalog, name)
	if !ok {
		return "", unknownStyle(name, catalog)
	}
	if err := cfg.Set(appconfig.Style, found.style.GetName()); err != nil {
		return "", server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return found.style.GetName(), nil
}

// Paint sets one color of a style: a profile style file is edited in place, and a built-in or extension style is copied into an
// editable "<style>-custom" profile style first, which then replaces it as the active style.
func (s *service) Paint(ctx context.Context, request *appv1.PaintRequest) (*appv1.PaintResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Paint(ctx, cfg, request.GetPart(), request.GetColor(), request.GetStyle())
}

// Paint sets the color part of a style of cfg's profile to color, a #rrggbb value. An empty style names the active one. It answers
// with the style that holds the color, the file it is in, and whether the style was copied first.
func (v *Verbs) Paint(ctx context.Context, cfg *config.Config, part, color, style string) (*appv1.PaintResponse, error) {
	part = strings.ToLower(strings.TrimSpace(part))
	if !slices.Contains(stylefile.Parts(), part) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Unknown color %s. Use one of %s.",
			cmp.Or(part, `""`), strs.Or(stylefile.Parts())))
	}
	value := strings.TrimSpace(color)
	if !hexColor().MatchString(value) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%q is not a #rrggbb hex color, for example #ff8800.", value))
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	catalog := v.catalog(ctx, cfg)
	asked := cmp.Or(strings.TrimSpace(style), activeStyle(cfg))
	found, ok := named(catalog, asked)
	if !ok {
		return nil, unknownStyle(asked, catalog)
	}
	name := found.style.GetName()
	target, data, file := found, found.data, found.style.GetFile()
	forked := found.style.GetSource() != appv1.StyleSource_STYLE_SOURCE_PROFILE
	if forked {
		fork := name + forkSuffix
		if held, ok := named(catalog, fork); ok && held.style.GetSource() == appv1.StyleSource_STYLE_SOURCE_PROFILE {
			// An earlier tweak already made the copy: keep its other edits and change only this color.
			target, data, file = held, held.data, held.style.GetFile()
		} else {
			file = filepath.ToSlash(filepath.Join(stylesFolder, fork+".yaml"))
			if fsx.Lexists(filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(file))) {
				return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("The file %s already exists but does not hold the "+
					"style %s. Rename or remove it, then try again.", file, fork))
			}
			target = worn{style: &appv1.Style{Name: fork, Source: appv1.StyleSource_STYLE_SOURCE_PROFILE, File: file}}
			var err error
			if data, err = forkOf(found, fork, part); err != nil {
				return nil, server.Refuse(connect.CodeInternal, err)
			}
		}
	}
	painted, err := paintColor(data, part, value)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("Could not change %s: %s", file, strs.Full(err.Error())))
	}
	if _, err := stylefile.Parse(strings.TrimSuffix(filepath.Base(file), ".yaml"), painted); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("Could not change %s: %s", file, strs.Full(err.Error())))
	}
	path := fsx.Resolved(filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(file)))
	if err := fsx.Replace(path, painted, styleMode); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("Could not save %s: %s", file, strs.Full(err.Error())))
	}
	if forked {
		if err := replaceWorn(cfg, name, target.style.GetName()); err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
	}
	return &appv1.PaintResponse{Style: target.style.GetName(), File: file, Forked: forked}, nil
}

// replaceWorn moves every style setting that names from to to, and makes to the active style when no setting named from.
func replaceWorn(cfg *config.Config, from, to string) error {
	moved := false
	for _, key := range []string{appconfig.Style, appconfig.Light} {
		if strings.EqualFold(strings.TrimSpace(cfg.GetString(key)), from) {
			if err := cfg.Set(key, to); err != nil {
				return err
			}
			moved = true
		}
	}
	if moved {
		return nil
	}
	return cfg.Set(appconfig.Style, to)
}

// catalog lists the styles available to cfg's profile: built-in styles, then the profile's style files, then extension styles, each in
// name order. A profile style hides an extension style with the same name, and files that do not parse are left out.
func (v *Verbs) catalog(ctx context.Context, cfg *config.Config) []worn {
	spoken := lang.Of(ctx)
	var out []worn
	for _, spec := range stylefile.Builtins() {
		out = append(out, worn{style: &appv1.Style{
			Name:   spec.Name,
			Source: appv1.StyleSource_STYLE_SOURCE_BUILTIN,
			About:  spoken.Copy("style:"+spec.Name+":about", spec.About),
			Plain:  spec.Plain,
			Colors: hexMap(spec.Colors),
			Ring:   hexSlice(spec.Ring),
		}})
	}
	seen := map[string]bool{}
	var mine []worn
	for _, skin := range skinsOf(cfg) {
		file, err := stylefile.Parse(skin.GetName(), skin.GetData())
		if err != nil || seen[file.Name] {
			continue
		}
		seen[file.Name] = true
		resolved := file.Resolve()
		mine = append(mine, worn{style: &appv1.Style{
			Name:   file.Name,
			Source: appv1.StyleSource_STYLE_SOURCE_PROFILE,
			About:  file.About,
			File:   filepath.ToSlash(filepath.Join(stylesFolder, skin.GetName()+".yaml")),
			Base:   file.Base,
			Plain:  resolved.Plain,
			Colors: hexMap(resolved.Colors),
			Ring:   hexSlice(resolved.Ring),
		}, data: skin.GetData()})
	}
	var bundled []worn
	if v.extensions != nil {
		for _, style := range v.extensions.Styles(cfg) {
			file, err := stylefile.Parse(style.Name, style.Data)
			if err != nil || seen[file.Name] {
				continue
			}
			seen[file.Name] = true
			resolved := file.Resolve()
			bundled = append(bundled, worn{style: &appv1.Style{
				Name:      file.Name,
				Source:    appv1.StyleSource_STYLE_SOURCE_EXTENSION,
				About:     file.About,
				Extension: style.Extension,
				Base:      file.Base,
				Plain:     resolved.Plain,
				Colors:    hexMap(resolved.Colors),
				Ring:      hexSlice(resolved.Ring),
			}, data: style.Data})
		}
	}
	byName := func(a, b worn) int { return strings.Compare(a.style.GetName(), b.style.GetName()) }
	slices.SortFunc(mine, byName)
	slices.SortFunc(bundled, byName)
	return slices.Concat(out, mine, bundled)
}

// hexMap formats each 24-bit RGB entry as lowercase #rrggbb and returns nil when colors is empty.
func hexMap(colors map[string]stylefile.RGB) map[string]string {
	if len(colors) == 0 {
		return nil
	}
	out := make(map[string]string, len(colors))
	for part, rgb := range colors {
		out[part] = rgb.Hex()
	}
	return out
}

// hexSlice formats each 24-bit RGB stop as lowercase #rrggbb in order and returns nil when ring is empty.
func hexSlice(ring []stylefile.RGB) []string {
	if len(ring) == 0 {
		return nil
	}
	out := make([]string, len(ring))
	for i, rgb := range ring {
		out[i] = rgb.Hex()
	}
	return out
}

// named finds a style in catalog by name without regard to case.
func named(catalog []worn, name string) (worn, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, each := range catalog {
		if each.style.GetName() == name {
			return each, true
		}
	}
	return worn{}, false
}

// unknownStyle refuses an unavailable style name and lists the available styles.
func unknownStyle(name string, catalog []worn) error {
	names := make([]string, len(catalog))
	for i, each := range catalog {
		names[i] = each.style.GetName()
	}
	return connect.NewError(connect.CodeNotFound, fmt.Sprintf("Unknown style %s. Available styles: %s.", cmp.Or(strings.TrimSpace(name),
		`""`), strs.And(names)))
}

// lightStyle returns the lowercase name of the style cfg's profile uses on a light background, the default light style when the
// setting is blank.
func lightStyle(cfg *config.Config) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(appconfig.Light))), appconfig.LightDefault)
}

// activeStyle returns the lowercase name of cfg's active style, the default style when the setting is blank.
func activeStyle(cfg *config.Config) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(appconfig.Style))), stylefile.DefaultName)
}

// forkOf returns the starting contents of fork, the editable copy of from: a built-in style becomes a file that sets it as its base,
// and an extension style is copied completely under the new name so its full palette, glyphs, and art carry over.
func forkOf(from worn, fork, part string) ([]byte, error) {
	about := strs.Capital(from.style.GetName()) + " with a custom " + part + " color"
	if from.style.GetSource() == appv1.StyleSource_STYLE_SOURCE_BUILTIN {
		return encoded(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Content: []*yaml.Node{
			scalar("name"), scalar(fork), scalar("about"), scalar(about), scalar("base"), scalar(from.style.GetName())}}}})
	}
	doc, root, err := mapping(from.data)
	if err != nil {
		return nil, err
	}
	put(root, "name", scalar(fork))
	put(root, "about", scalar(about))
	return encoded(doc)
}

// paintColor sets colors.<part> to value in a style file, keeping every other key, comment and the key order as they were.
func paintColor(data []byte, part, value string) ([]byte, error) {
	doc, root, err := mapping(data)
	if err != nil {
		return nil, err
	}
	colors := lookup(root, "colors")
	if colors == nil || colors.Kind != yaml.MappingNode {
		colors = &yaml.Node{Kind: yaml.MappingNode}
		put(root, "colors", colors)
	}
	color := scalar(value)
	// A bare # starts a YAML comment, so the color is always quoted.
	color.Style = yaml.DoubleQuotedStyle
	put(colors, part, color)
	return encoded(doc)
}

// mapping parses a style file into a document with a mapping at the root, creating the mapping for an empty file.
func mapping(data []byte) (*yaml.Node, *yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("the style file is not valid YAML: %w", err)
	}
	if doc.Kind != yaml.DocumentNode {
		doc = yaml.Node{Kind: yaml.DocumentNode}
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind == yaml.ScalarNode && doc.Content[0].Tag == "!!null" {
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil, errors.New("the style file does not hold a mapping of style keys")
	}
	return &doc, root, nil
}

// lookup returns the value of key in a mapping node, or nil.
func lookup(node *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// put sets key to value in a mapping node, replacing the value in place so the key's comments and position stay, or appends it.
func put(node *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			was := node.Content[i+1]
			value.LineComment, value.HeadComment, value.FootComment = was.LineComment, was.HeadComment, was.FootComment
			node.Content[i+1] = value
			return
		}
	}
	node.Content = append(node.Content, scalar(key), value)
}

// scalar returns a plain string scalar node.
func scalar(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

// encoded writes a YAML document with two-space indentation.
func encoded(doc *yaml.Node) ([]byte, error) {
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(doc); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// stylesDir returns the profile's styles folder.
func stylesDir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), stylesFolder)
}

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
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// forkSuffix names the editable profile copy of a built-in or extension style.
const forkSuffix = "-custom"

// styleMode is the permission of a new style file.
const styleMode = 0o644

// hexColor matches the only color form Paint accepts.
var hexColor = lazyRegexp(`^#[0-9a-fA-F]{6}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// worn is one style a profile can wear, with the file contents a fork copies.
type worn struct {
	style *appv1.Style
	// data holds the style file for profile and extension styles.
	data []byte
}

// Styles lists every style the profile can wear and marks the active one.
func (s *service) Styles(ctx context.Context, request *appv1.StylesRequest) (*appv1.StylesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	active := activeStyle(cfg)
	response := &appv1.StylesResponse{Active: active}
	for _, each := range s.catalog(cfg) {
		each.style.Active = each.style.GetName() == active
		response.Styles = append(response.Styles, each.style)
	}
	return response, nil
}

// Wear makes the named style the profile's active style.
func (s *service) Wear(ctx context.Context, request *appv1.WearRequest) (*appv1.WearResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	catalog := s.catalog(cfg)
	found, ok := named(catalog, request.GetName())
	if !ok {
		return nil, unknownStyle(request.GetName(), catalog)
	}
	if err := cfg.Set(appconfig.Style, found.style.GetName()); err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &appv1.WearResponse{Name: found.style.GetName()}, nil
}

// Paint sets one color of a style: a profile style file is edited in place, and a built-in or extension style is copied into an
// editable "<style>-custom" profile style first, which then replaces it as the active style.
func (s *service) Paint(ctx context.Context, request *appv1.PaintRequest) (*appv1.PaintResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	part := strings.ToLower(strings.TrimSpace(request.GetPart()))
	if !slices.Contains(stylefile.Parts(), part) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Unknown color %s. Use one of %s.",
			cmp.Or(part, `""`), strs.Or(stylefile.Parts())))
	}
	value := strings.TrimSpace(request.GetColor())
	if !hexColor().MatchString(value) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%q is not a #rrggbb hex color, for example #ff8800.", value))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	catalog := s.catalog(cfg)
	asked := cmp.Or(strings.TrimSpace(request.GetStyle()), activeStyle(cfg))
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
		if err := s.replaceWorn(cfg, name, target.style.GetName()); err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
	}
	return &appv1.PaintResponse{Style: target.style.GetName(), File: file, Forked: forked}, nil
}

// replaceWorn moves every style setting that names from to to, and makes to the active style when no setting named from.
func (s *service) replaceWorn(cfg *config.Config, from, to string) error {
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

// catalog lists the styles cfg's profile can wear: built-in styles, then the profile's style files, then extension styles, each in
// name order. A profile style hides an extension style of the same name, and files that do not parse are left out.
func (s *service) catalog(cfg *config.Config) []worn {
	var out []worn
	for _, name := range stylefile.Builtin() {
		out = append(out, worn{style: &appv1.Style{Name: name, Source: appv1.StyleSource_STYLE_SOURCE_BUILTIN}})
	}
	seen := map[string]bool{}
	var mine []worn
	for _, skin := range skinsOf(cfg) {
		file, err := stylefile.Parse(skin.GetName(), skin.GetData())
		if err != nil || seen[file.Name] {
			continue
		}
		seen[file.Name] = true
		mine = append(mine, worn{style: &appv1.Style{Name: file.Name, Source: appv1.StyleSource_STYLE_SOURCE_PROFILE, About: file.About,
			File: filepath.ToSlash(filepath.Join(stylesFolder, skin.GetName()+".yaml"))}, data: skin.GetData()})
	}
	var bundled []worn
	if s.extensions != nil {
		for _, style := range s.extensions.Styles(cfg) {
			file, err := stylefile.Parse(style.Name, style.Data)
			if err != nil || seen[file.Name] {
				continue
			}
			seen[file.Name] = true
			bundled = append(bundled, worn{style: &appv1.Style{Name: file.Name, Source: appv1.StyleSource_STYLE_SOURCE_EXTENSION,
				About: file.About, Extension: style.Extension}, data: style.Data})
		}
	}
	byName := func(a, b worn) int { return strings.Compare(a.style.GetName(), b.style.GetName()) }
	slices.SortFunc(mine, byName)
	slices.SortFunc(bundled, byName)
	return slices.Concat(out, mine, bundled)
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

// unknownStyle refuses a style name the profile cannot wear and lists the ones it can.
func unknownStyle(name string, catalog []worn) error {
	names := make([]string, len(catalog))
	for i, each := range catalog {
		names[i] = each.style.GetName()
	}
	return connect.NewError(connect.CodeNotFound, fmt.Sprintf("Unknown style %s. Available styles: %s.", cmp.Or(strings.TrimSpace(name),
		`""`), strs.And(names)))
}

// activeStyle returns the lowercase name of cfg's active style, the default style when the setting is blank.
func activeStyle(cfg *config.Config) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(appconfig.Style))), stylefile.DefaultName)
}

// forkOf returns the starting contents of fork, the editable copy of from: a built-in style becomes a file that names it as its base,
// and an extension style is copied whole under the new name so its full palette, glyphs and art carry over.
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

// mapping parses a style file into a document whose root is a mapping, creating the mapping for an empty file.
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
